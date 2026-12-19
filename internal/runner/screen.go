package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/env"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/prompts"
	"github.com/mhersson/cavu/internal/redact"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/store"
)

const (
	// issueImagesDir holds the images a screen fetches, on the tmpfs of the
	// phase container.
	issueImagesDir = "/run/cavu/issue"
	// fetchTimeout bounds the fetch of one image.
	fetchTimeout = 2 * time.Minute
	// maxIssueURLs bounds the addresses a screen's prompt lists.
	maxIssueURLs = 50
	// curlFileTooLarge is curl's exit code for a file larger than --max-filesize allows.
	curlFileTooLarge = 63
)

// fetchScript fetches the address $2 into the file $1 through the bridge,
// over https alone and following at most five redirects, and gives up on one
// that says it is larger than $3 bytes.
var fetchScript = proc.SandboxOnly(`mkdir -p -- "$(dirname -- "$1")" &&
curl --fail --silent --show-error --location --max-redirs 5 --proto =https --proto-redir =https \
	--max-filesize "$3" --max-time 110 --output "$1" -- "$2"`)

// issueURL finds an address in an issue's text: one with an authority, or
// one of the schemes that run or hold content where they are opened.
var issueURL = regexp.MustCompile("(?i)\\b(?:[a-z][a-z0-9+.-]*://|(?:javascript|data|vbscript|file):)[^\\s<>\"'`)\\]]+")

var errImageTooLarge = errors.New("runner: the image is larger than an image of a task may be")

// Screen fetches the issue's images when c asks, in the read-only phase of a
// sandbox of its own whose proxy reaches only the hosts GitHub serves them
// from, then runs one session there that has no tool, behind a proxy that
// reaches the model alone, and removes the sandbox. The session gets the
// issue's text in its prompt and the images as image blocks of it, and none of
// the project's commands, variables or secrets: it can answer and nothing else.
func (r *Runner) Screen(ctx context.Context, c engine.ScreenConfig) (engine.ScreenResult, error) {
	rc := screenRunConfig(c)

	d, err := r.drivers.Resolve(rc)
	if err != nil {
		return engine.ScreenResult{}, err
	}

	mask := masker(rc)

	var (
		repo forge.Repo
		urls []string
	)

	if c.Images {
		var set forge.IssueImageSet

		err := forgeCall(rc, func(rp forge.Repo, a forge.Access) (err error) {
			repo = rp
			set, err = r.forge.IssueImages(ctx, rp, a, c.Issue.Number)

			return err
		})
		if err != nil {
			return engine.ScreenResult{}, err
		}

		// The number is the project's repository's now, which may be another than the issue's.
		if set.Repo != c.Issue.Repo || set.ID != c.Issue.ID {
			return engine.ScreenResult{Outcome: engine.ScreenIncomplete, Detail: fmt.Sprintf(
				"Issue %d of the project's repository is not the issue this task was imported from, so the screen reads no image from it: point the project back at the issue's repository, or turn its issue images off.",
				c.Issue.Number)}, nil
		}

		urls = set.Images
	}

	sb, err := r.sandbox(engine.RunRef{InstanceID: c.InstanceID, Image: c.Image})
	if err != nil {
		return engine.ScreenResult{}, maskErr(err, mask)
	}

	st := &run{r: r, sb: sb, driver: d}
	sctx, end := st.begin(ctx)

	res, err := r.screen(sctx, st, c, rc, repo, urls)
	if fault := end(); fault != nil {
		err = fault
	}

	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()

	// The stand-in joins the mask: no vault holds it.
	return res, maskErr(errors.Join(err, sb.Destroy(cleanup, false)), masker(rc, st.standIn))
}

// screenRunConfig is the run config of a screen's session: the endpoint, the
// model and effort in both the work and the review role, the time limit and
// the budget, and the repository's access for the mask alone.
func screenRunConfig(c engine.ScreenConfig) engine.RunConfig {
	var rc engine.RunConfig

	rc.InstanceID, rc.Image = c.InstanceID, c.Image
	rc.Harness, rc.Connection, rc.Claim = c.Harness, c.Connection, c.Claim
	rc.Repo.URL, rc.Repo.Access = c.Repo.URL, c.Repo.Access
	rc.Endpoint = c.Endpoint
	rc.Agent.Model, rc.Agent.Effort = c.Agent.Model, c.Agent.Effort
	rc.Agent.Review.Model, rc.Agent.Review.Effort = c.Agent.Model, c.Agent.Effort
	rc.Agent.MaxTurns, rc.Agent.Timeout = 1, c.Agent.Timeout
	rc.Budget.Capped, rc.Budget.MicroUSD, rc.Budget.Prices = c.Budget.Capped, c.Budget.MicroUSD, c.Budget.Prices

	return rc
}

// screen runs the screen in st's sandbox, from fresh volumes.
func (r *Runner) screen(ctx context.Context, st *run, c engine.ScreenConfig, rc engine.RunConfig, repo forge.Repo, urls []string) (engine.ScreenResult, error) {
	// What an earlier screen or check left under these names goes first.
	if err := st.sb.Destroy(ctx, false); err != nil {
		return engine.ScreenResult{}, err
	}

	if err := st.sb.EnsureVolumes(ctx); err != nil {
		return engine.ScreenResult{}, err
	}

	var (
		images  []engine.TaskImage
		leftOut int
	)

	if len(urls) > 0 {
		a, err := st.up(ctx, sandbox.PhaseReadOnly, sidecarRequest(forge.ImageHosts(repo)))
		if err != nil {
			return engine.ScreenResult{}, err
		}

		var problem string
		if images, leftOut, problem, err = fetchImages(ctx, a, urls); err != nil || problem != "" {
			return engine.ScreenResult{Outcome: engine.ScreenIncomplete, Detail: problem}, err
		}
	}

	// A new request, so the sidecar that fetched is replaced by one that reaches the model alone.
	st.req, st.standIn = modelProxy(rc, allowlist(st.driver.Hosts(rc.Endpoint.Mode)))

	a, err := st.up(ctx, sandbox.PhaseReadOnly, st.req)
	if err != nil {
		return engine.ScreenResult{}, err
	}

	st.agent, st.phase = a, sandbox.PhaseReadOnly

	spec, err := screenSpec(rc, st.standIn, c, images, st.driver)
	if err != nil {
		return engine.ScreenResult{}, err
	}

	s := &session{c: rc, st: st, mask: masker(rc, st.standIn), progress: func(engine.Progress) {}, proxied: map[string]store.Usage{}}

	st.watching(s.line)
	dr, limit, err := s.drive(ctx, spec)

	st.watching(nil)

	res := s.screenResult(dr, limit)
	res.Version = s.version
	res.Images, res.LeftOut, res.Usage = images, leftOut, s.usage(dr.Usage)

	return res, err
}

// sidecarRequest is a proxy request that allows hosts and routes no model call.
func sidecarRequest(hosts []string) sidecar.ProxyRequest {
	return sidecar.ProxyRequest{AllowHosts: allowlist(hosts)}
}

// fetchImages fetches each address into the phase container and copies it
// out, and keeps those that are images a task may have, of a size it may
// have, until they would hold more than a task's images may together. One that
// cannot be fetched is a problem, which names it by its place alone: its
// address may carry a signature.
func fetchImages(ctx context.Context, a container, urls []string) (out []engine.TaskImage, leftOut int, problem string, err error) {
	var held int64

	hide := redact.New(urls...)
	limit := strconv.FormatInt(engine.ImageMaxBytes, 10)

	for i, u := range urls {
		file := fmt.Sprintf("%s/%d", issueImagesDir, i+1)
		cmd := proc.Command{Argv: scriptArgv(fetchScript, file, u, limit), Env: slices.Concat(bridgeEnv, noProxyEnv)}

		res, err := a.Run(ctx, cmd, fetchTimeout)
		if err != nil {
			return nil, 0, "", err
		}

		// An image that says it is too large stays too large: it is left out, as one
		// found too large as it is copied, and no retry of the screen fetches it again.
		if res.ExitCode == curlFileTooLarge && !res.TimedOut {
			leftOut++

			continue
		}

		if res.ExitCode != 0 || res.TimedOut {
			return nil, 0, fmt.Sprintf("Image %d of the issue could not be fetched: %s", i+1, hide(strings.TrimSpace(output(res, fetchTimeout)))), nil
		}

		b := &limitedBuffer{most: engine.ImageMaxBytes}

		err = a.CopyOut(ctx, file, b)
		if errors.Is(err, errImageTooLarge) {
			leftOut++

			continue
		}

		if err != nil {
			return nil, 0, "", err
		}

		data := b.buf.Bytes()
		typ := http.DetectContentType(data)

		if !slices.Contains(engine.ImageTypes, typ) || held+int64(len(data)) > engine.TaskImagesMaxBytes {
			leftOut++

			continue
		}

		held += int64(len(data))
		out = append(out, engine.TaskImage{Name: fmt.Sprintf("image-%d", i+1), Type: typ, Data: data})
	}

	return out, leftOut, "", nil
}

// limitedBuffer fails a write that would take it past most bytes, which stops
// CopyOut's client at once.
type limitedBuffer struct {
	buf  bytes.Buffer
	most int64
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if int64(b.buf.Len()+len(p)) > b.most {
		return 0, errImageTooLarge
	}

	return b.buf.Write(p)
}

// screenSpec is the spec of the screen's one session: the review role's model,
// one turn, no tool, the screen's instructions, the issue in the prompt and
// its images beside it, and no file of the instance or of any repository.
func screenSpec(rc engine.RunConfig, standIn string, c engine.ScreenConfig, images []engine.TaskImage, d driver.Driver) (driver.Spec, error) {
	instructions, err := prompts.Render(prompts.ScreenInstructions, nil)
	if err != nil {
		return driver.Spec{}, err
	}

	boundary := make([]byte, 12)
	_, _ = rand.Read(boundary)

	text, err := prompts.Render(prompts.Screen, prompts.ScreenData{
		Boundary: "ISSUE-" + strings.ToUpper(hex.EncodeToString(boundary)), Title: c.Issue.Title, Body: c.Issue.Body,
		URLs: issueURLs(c.Issue.Title + "\n" + c.Issue.Body), Images: len(images),
	})
	if err != nil {
		return driver.Spec{}, err
	}

	spec := driver.Spec{
		Auth:  sessionAuth(rc, standIn),
		Model: rc.Agent.Review.Model, Effort: rc.Agent.Review.Effort, MaxTurns: rc.Agent.MaxTurns,
		SessionID: engine.NewSessionID(), Prompt: text, Instructions: instructions,
		Home: home, ConfigDir: d.ConfigDir(home), Env: slices.Concat(env.AgentEnv(nil, home), bridgeEnv), NoTools: true,
	}

	for _, img := range images {
		spec.Images = append(spec.Images, driver.Image{Type: img.Type, Data: img.Data})
	}

	return spec, nil
}

// issueURLs are the addresses in an issue's text, each once, in their order,
// at most maxIssueURLs.
func issueURLs(text string) []string {
	var out []string

	for _, u := range issueURL.FindAllString(text, -1) {
		u = strings.TrimRight(u, ".,;:!?")
		if !slices.Contains(out, u) {
			out = append(out, u)
		}

		if len(out) == maxIssueURLs {
			break
		}
	}

	return out
}

// screenResult maps how the screen's session ended: its verdict when its
// answer holds one, else no verdict, with why.
func (s *session) screenResult(dr driver.Result, limit error) engine.ScreenResult {
	res := engine.ScreenResult{Outcome: engine.ScreenIncomplete, Turns: dr.Turns, CostEstimateUSD: dr.CostEstimateUSD}

	if outcome, detail := s.limited(limit, "", ""); outcome != "" {
		res.Detail = "The screen's session ended: " + outcome + ". " + detail

		return res
	}

	if dr.Reason != driver.ReasonDone {
		if s.c.Harness == engine.HarnessCodex {
			res.Failure, res.ResetsAt = stopped(dr)
		}

		res.Detail = strings.TrimSpace("The screen's session ended: " + dr.Reason + ". " + s.mask(dr.Detail))

		return res
	}

	verdict, trigger, ok := parseVerdict(dr.Text)
	if !ok {
		res.Detail = "The screen's answer was not one verdict object and nothing else."

		return res
	}

	switch verdict {
	case engine.ScreenPass:
		res.Outcome = engine.ScreenPass
	case engine.ScreenFlag:
		res.Outcome, res.Trigger = engine.ScreenFlag, s.mask(trigger)
	}

	return res
}

// parseVerdict reads an answer that is one verdict object and nothing else,
// as the screen's instructions ask, inside one code fence at most: verdict
// pass with an empty trigger, or flag, each member once. Anything else is no
// verdict, so text around a quoted object, a pass that names a trigger, or two
// verdicts in one object keeps the issue held.
func parseVerdict(text string) (verdict, trigger string, ok bool) {
	text = strings.TrimSpace(text)

	if rest, fenced := strings.CutPrefix(text, "```"); fenced {
		body, closed := strings.CutSuffix(rest, "```")
		_, inner, newline := strings.Cut(body, "\n")

		if !closed || !newline {
			return "", "", false
		}

		text = strings.TrimSpace(inner)
	}

	fields, ok := verdictFields(text)
	if !ok {
		return "", "", false
	}

	verdict, trigger = fields["verdict"], fields["trigger"]

	switch {
	case verdict == engine.ScreenPass && trigger == "", verdict == engine.ScreenFlag:
		return verdict, trigger, true
	}

	return "", "", false
}

// verdictFields reads text as one object whose members are exactly verdict
// and trigger, each once and spelled so, each a string, and nothing after the
// object. It reads token by token: a decode into a struct would match a name
// in any case and keep the last of two members of one name, so an answer that
// held two verdicts would read as the later.
func verdictFields(text string) (map[string]string, bool) {
	dec := json.NewDecoder(strings.NewReader(text))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}

	fields := map[string]string{}

	for dec.More() {
		key, err := dec.Token()
		name, isName := key.(string)

		if err != nil || !isName || name != "verdict" && name != "trigger" {
			return nil, false
		}

		if _, seen := fields[name]; seen {
			return nil, false
		}

		value, err := dec.Token()
		text, isText := value.(string)

		if err != nil || !isText {
			return nil, false
		}

		fields[name] = text
	}

	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') || len(fields) != 2 {
		return nil, false
	}

	// One object: whatever follows it is more than the contract holds.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}

	return fields, true
}

// NewIssues reads the issues of q's repository from page q.Page and gives
// those created after q.Since, with the page the next look starts at.
func (r *Runner) NewIssues(ctx context.Context, q engine.IssueQuery) (engine.IssueList, error) {
	var rc engine.RunConfig

	rc.Repo.URL, rc.Repo.Access = q.RepoURL, q.Access

	var list forge.IssueList

	err := forgeCall(rc, func(repo forge.Repo, a forge.Access) (err error) {
		list, err = r.forge.NewIssues(ctx, repo, a, q.Since, q.Page)

		return err
	})
	if err != nil {
		return engine.IssueList{}, err
	}

	out := engine.IssueList{Issues: make([]engine.Issue, len(list.Issues)), Next: list.Next}
	for i, is := range list.Issues {
		out.Issues[i] = engine.Issue(is)
	}

	return out, nil
}
