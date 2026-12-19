package codex

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proc"
)

type adapter struct{ version string }

var versionID = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,128}$`)

// New identifies this CAVU build to the app-server.
func New(version string) driver.Driver {
	if !versionID.MatchString(version) {
		version = "dev"
	}

	return adapter{version}
}

func (adapter) ConfigDir(home string) string { return path.Join(home, ".codex") }
func (adapter) Hosts(string) []string        { return nil }

func (adapter) Probe(ctx context.Context, t proc.Target) (string, error) {
	return Probe(ctx, t)
}

var ErrStart = errors.New("codex: cannot start app-server, check the sandbox image")

// ValidModel checks the local input format. Only a request can establish access.
func ValidModel(model, effort string) bool {
	return strings.TrimSpace(model) != "" && (effort == "" || versionID.MatchString(effort))
}

func validateSpec(s driver.Spec) error {
	switch {
	case s.Auth.Mode != "subscription" || s.MaxTurns < 1:
		return errors.New("codex: select a subscription model and set a positive turn limit")
	case !ValidModel(s.Model, s.Effort):
		return errors.New("codex: check the model and reasoning effort")
	case strings.TrimSpace(s.Prompt) == "" || len(s.Prompt) > requestLimit:
		return errors.New("codex: check the prompt and its size")
	case (s.Resume == "") == (s.SessionID == "") || uuid.Validate(cmp.Or(s.SessionID, s.Resume)) != nil:
		return errors.New("codex: supply one session UUID")
	case s.NoTools:
		if s.MaxTurns != 1 || s.WebTools || s.Resume != "" || s.ThreadID != "" || s.Recover || s.RecoverAdmitted ||
			len(s.OutputSchema) != 0 || strings.TrimSpace(s.Instructions) == "" {
			return errors.New("codex: supply a fresh one-turn screen with its instructions and no tools")
		}
	case s.MessageID == "" || len(s.MessageID) > 256 || len(s.ThreadID) > 256 || (s.RecoverAdmitted && !s.Recover) ||
		(s.ThreadID == "" && (s.BindThread == nil || s.Recover || s.Resume != "")):
		return errors.New("codex: the thread binding or message identity is missing")
	}

	left := requestLimit - len(s.Prompt)
	for _, i := range s.Images {
		if len(i.Data) == 0 || !slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, i.Type) {
			return errors.New("codex: supply nonempty PNG, JPEG, GIF or WebP images")
		}

		left -= base64.StdEncoding.EncodedLen(len(i.Data)) + 64
		if left < 0 {
			return errors.New("codex: reduce the size of the prompt images")
		}
	}

	return nil
}

func imageURL(i driver.Image) string {
	return "data:" + i.Type + ";base64," + base64.StdEncoding.EncodeToString(i.Data)
}

func (a adapter) Run(ctx context.Context, t proc.Target, s driver.Spec, sink func(driver.Event)) (driver.Result, error) {
	if err := validateSpec(s); err != nil {
		return driver.Result{}, err
	}

	if s.NoTools {
		return screen(ctx, t, s, sink)
	}

	schema, err := strictSchema(s.OutputSchema)
	if err != nil {
		return driver.Result{}, err
	}

	r := &session{spec: s, sink: sink, schema: schema, thread: s.ThreadID, res: driver.Result{
		Reason: driver.ReasonCrashed, SessionID: cmp.Or(s.SessionID, s.Resume), IsError: true, CostMissing: true,
	}}
	if s.Recover {
		r.res.Reason = driver.ReasonRecovery
	}

	setup, cancel := context.WithTimeout(ctx, time.Minute)

	cmd, instructions, err := prepareInvocation(setup, t, s)
	if err == nil {
		if r.p, err = t.Start(setup, cmd); err != nil {
			err = ErrStart
		}
	}

	cancel()

	if err != nil {
		if ctx.Err() != nil {
			return r.interrupted(), nil
		}

		return driver.Result{}, err
	}

	err = r.run(ctx, a.version, instructions)
	if stopErr := r.shutdown(ctx, err); stopErr != nil {
		if errors.Is(stopErr, errStop) {
			return r.res, errStop
		}

		if err == nil || r.res.Reason == driver.ReasonResumeRefused {
			err, r.res.Reason = stopErr, driver.ReasonCrashed
		}
	}

	if ctx.Err() != nil {
		return r.interrupted(), nil
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		r.res.Detail = "The Codex app-server timed out. Check the sandbox and retry."
	case err != nil:
		r.res.Detail = err.Error()
	default:
		r.res.Reason, r.res.IsError = driver.ReasonDone, false
		r.res.Structured = json.RawMessage(r.answer)
	}

	return r.res, nil
}

type session struct {
	p      proc.Process
	spec   driver.Spec
	sink   func(driver.Event)
	res    driver.Result
	schema json.RawMessage

	seq          int
	writing      <-chan bool
	pending      []message
	thread, turn string
	answer       string
	items        map[string]string
	retries      int
	total        int64
}

func (r *session) interrupted() driver.Result {
	r.res.Reason, r.res.Detail = driver.ReasonInterrupted, "Codex was interrupted. Check the session deadline and retry."

	return r.res
}

func (r *session) run(ctx context.Context, version, instructions string) error {
	var init struct{ UserAgent string }
	if err := r.call(ctx, "initialize", object{"clientInfo": object{"name": "cavu", "version": version}}, &init); err != nil {
		return err
	}

	if !strings.HasPrefix(init.UserAgent, "cavu/"+Version+" ") {
		return errors.New("unexpected Codex version, rebuild the sandbox image")
	}

	if err := r.send(ctx, object{"method": "initialized", "params": object{}}); err != nil {
		return err
	}

	s := r.spec
	params := object{
		"cwd": s.Dir, "approvalPolicy": "never", "model": s.Model, "modelProvider": "cavu",
	}

	method := "thread/start"
	if r.thread != "" {
		method = "thread/resume"
		params["threadId"], params["excludeTurns"] = r.thread, true
	} else {
		params["developerInstructions"] = instructions
	}

	if s.ReadOnly {
		params["sandbox"] = "read-only"
	}

	var opened struct {
		Model, ModelProvider, ApprovalPolicy string
		Thread                               struct{ ID, ModelProvider string }
	}

	if err := r.call(ctx, method, params, &opened); err != nil {
		return err
	}

	if opened.Model != s.Model || opened.ModelProvider != "cavu" || opened.Thread.ModelProvider != "cavu" ||
		opened.ApprovalPolicy != "never" || opened.Thread.ID == "" || len(opened.Thread.ID) > 256 ||
		(r.thread != "" && opened.Thread.ID != r.thread) {
		return errors.New("the Codex app-server opened an unexpected thread, check the model, provider and saved session")
	}

	if r.thread == "" {
		r.thread = opened.Thread.ID

		bind, cancel := context.WithTimeout(ctx, rpcTimeout)
		err := s.BindThread(bind, r.thread)

		cancel()

		if err != nil {
			return errors.New("cannot save the Codex thread, check the task store and retry")
		}
	}

	r.sink(driver.Event{Kind: driver.KindStarted, SessionID: r.res.SessionID, Model: s.Model, Version: Version})

	if s.Recover {
		if handled, err := r.recoverTurn(ctx); handled || err != nil {
			return err
		}
	}

	r.res.Reason = driver.ReasonCrashed

	// The pinned server keeps its initial developer instructions on resume.
	// Refresh them only for a new turn, never when replaying a saved answer.
	if s.ThreadID != "" && instructions != "" {
		item := object{"type": "message", "role": "developer", "content": []object{{"type": "input_text", "text": instructions}}}
		if err := r.call(ctx, "thread/inject_items", object{"threadId": r.thread, "items": []object{item}}, &struct{}{}); err != nil {
			return err
		}
	}

	return r.startTurn(ctx)
}

func (r *session) startTurn(ctx context.Context) error {
	s := r.spec
	input := make([]object, 0, len(s.Images)+1)

	for _, i := range s.Images {
		input = append(input, object{"type": "image", "url": imageURL(i)})
	}

	input = append(input, object{"type": "text", "text": s.Prompt})
	// Turn execution uses CAVU's mount. A nested read-only sandbox can
	// prevent even reads on runtimes that disallow user namespaces.
	params := object{
		"threadId": r.thread, "clientUserMessageId": s.MessageID, "input": input, "model": s.Model,
		"outputSchema": r.schema, "approvalPolicy": "never", "cwd": s.Dir,
		"sandboxPolicy": object{"type": "externalSandbox", "networkAccess": "restricted"},
	}

	if s.Effort != "" {
		params["effort"] = s.Effort
	}

	var started struct{ Turn turn }
	if err := r.call(ctx, "turn/start", params, &started); err != nil {
		return err
	}

	r.turn = started.Turn.ID
	if r.turn == "" || len(r.turn) > 256 || started.Turn.Status != "inProgress" || started.Turn.Error != nil {
		return errProtocol
	}

	// Runner calls always carry the session deadline.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, 5*time.Hour)
		defer cancel()
	}

	for range 1 << 20 {
		m, err := r.next(ctx)
		if err != nil {
			return err
		}

		done, err := r.notify(m)
		if err != nil || done {
			return err
		}
	}

	return errors.New("the Codex app-server exceeded the session event limit, split the task")
}

func (r *session) recoverTurn(ctx context.Context) (bool, error) {
	var history struct{ Data []turn }
	if err := r.call(ctx, "thread/turns/list", object{"threadId": r.thread, "limit": 1, "itemsView": "full", "sortDirection": "desc"}, &history); err != nil {
		return false, err
	}

	if history.Data == nil || len(history.Data) > 1 {
		return false, errProtocol
	}

	for _, last := range history.Data {
		if last.ItemsView != "full" || last.ID == "" || last.Items == nil {
			return false, errProtocol
		}

		identified, match := false, false

		for _, i := range last.Items {
			switch i.Type {
			case "userMessage":
				if identified || i.ClientID == "" {
					return false, errProtocol
				}

				identified = true
				match = i.ClientID == r.spec.MessageID
			case "agentMessage":
				if !match || last.Status != "completed" {
					continue
				}

				if err := r.agentMessage(i, false); err != nil {
					return false, err
				}
			default:
				r.answer = ""
			}
		}

		if !identified && (last.Status != "completed" || last.Error != nil) {
			return false, errProtocol
		}

		if match {
			if last.Status != "completed" || last.Error != nil {
				if last.Status == "interrupted" || last.Status == "failed" {
					r.res.Reason = driver.ReasonTurnStopped
				}

				return false, errors.New("the previous Codex turn did not complete, inspect its changes before continuing")
			}

			return true, r.validateAnswer()
		}
	}

	if r.spec.RecoverAdmitted {
		return false, errors.New("the saved Codex thread cannot confirm the previous request, inspect its changes before continuing")
	}

	return false, nil
}
