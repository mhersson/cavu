package engine

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"strconv"

	"github.com/mhersson/cavu/internal/store"
)

// Selection is the non-secret part of a run claim that follows the task's
// sessions. Connection is an opaque registration reference, never a login.
type Selection struct {
	Harness      string `json:"harness"`
	Mode         string `json:"mode"`
	Connection   string `json:"connection,omitempty"`
	Model        string `json:"model"`
	Effort       string `json:"effort,omitempty"`
	ReviewModel  string `json:"model_review"`
	ReviewEffort string `json:"effort_review,omitempty"`
	StrongModel  string `json:"model_strong"`
	StrongEffort string `json:"effort_strong,omitempty"`
}

func selectionOf(c RunConfig) *Selection {
	return &Selection{
		Harness: c.Harness, Mode: c.Endpoint.Mode, Connection: c.Connection,
		Model: c.Agent.Model, Effort: c.Agent.Effort,
		ReviewModel: c.Agent.Review.Model, ReviewEffort: c.Agent.Review.Effort,
		StrongModel: c.Agent.Strong.Model, StrongEffort: c.Agent.Strong.Effort,
	}
}

func (s *Selection) apply(values map[string]string) {
	values["harness"], values["endpoint_mode"] = s.Harness, s.Mode
	values[keyModelWork], values[keyEffortWork] = s.Model, s.Effort
	values["model_review"], values["effort_review"] = s.ReviewModel, s.ReviewEffort
	values["model_strong"], values["effort_strong"] = s.StrongModel, s.StrongEffort
}

func (l *Loop) maskHarness(ctx context.Context, taskID int64) (string, error) {
	if taskID != 0 {
		events, err := l.Store.EventsOmitting(ctx, taskID, ProgressTypes...)
		if err != nil {
			return "", err
		}

		f := Reduce(events)
		if f.Selection != nil {
			return f.Selection.Harness, nil
		}

		if f.LastRun != 0 {
			return HarnessClaudeCode, nil
		}

		t, err := l.Store.Task(ctx, taskID)
		if err != nil {
			return "", err
		}

		if h := t.Overrides["harness"]; h != "" {
			return h, nil
		}
	}

	settings, err := l.Store.Settings(ctx)

	return settings["harness"], err
}

func (l *Loop) binding(ctx context.Context, f Facts, overrides map[string]string) (*Selection, error) {
	if f.Selection != nil {
		return f.Selection, nil
	}

	if f.LastRun == 0 {
		ref, frozen := overrides[replayConnection]
		if !frozen {
			return nil, nil
		}

		reader := settingsReader{values: overrides}
		s := selectionOf(reader.read())

		s.Connection = ref
		if reader.err != nil || s.Model == "" || s.Mode == "" || s.Harness != overrides["harness"] || (s.Harness == HarnessCodex) != (ref != "") {
			return nil, refuse("invalid saved replay selection, start a new replay")
		}

		return s, nil
	}

	// A run without a selection predates harness choice. Only the defaults
	// captured at upgrade can supply its original Claude Code settings.
	old, err := l.Store.LegacyAgentSettings(ctx)
	if err != nil {
		return nil, err
	}

	if old == nil {
		old = map[string]string{}
	}

	old["harness"] = HarnessClaudeCode

	for _, k := range []string{keyModelWork, keyEffortWork} {
		if v, ok := overrides[k]; ok {
			old[k] = v
		}
	}

	reader := settingsReader{values: old}

	s := selectionOf(reader.read())
	if s.Model == "" || (s.Mode != "subscription" && s.Mode != "key") {
		return s, errors.New("the previous Claude Code model or endpoint mode is unknown, cancel and restore this task to a draft or start a new task")
	}

	return s, nil
}

// resolveSelection overlays only the fixed fields. Time, turn and money
// limits, credentials and the project's switches are read for each action.
func (l *Loop) resolveSelection(ctx context.Context, values, overrides map[string]string, pinned *Selection) (map[string]string, *Selection, error) {
	if pinned != nil {
		if pinned.Harness != HarnessClaudeCode && pinned.Harness != HarnessCodex {
			return values, pinned, errors.New("unknown saved harness, restore the task to a draft or start a new task")
		}

		values = maps.Clone(values)
		pinned.apply(values)
	} else if len(overrides) > 0 {
		patch := map[string]string{}

		// A cross-harness replay compares an explicit work model and effort.
		// Its other roles inherit those choices regardless of saved defaults.
		if h := overrides["harness"]; h != "" && h != cmp.Or(values["harness"], HarnessClaudeCode) {
			for _, k := range modelKeys {
				patch[k] = ""
			}
		}

		for _, k := range []string{"harness", keyModelWork, keyEffortWork} {
			if v, ok := overrides[k]; ok {
				patch[k] = v
			}
		}

		next, err := ApplySettings(values, patch)
		if err != nil {
			return values, nil, err
		}

		values = next
	}

	reader := settingsReader{values: values}

	s := selectionOf(reader.read())
	if s.Harness == HarnessCodex {
		if s.Mode != "subscription" {
			return values, s, errors.New("the Codex harness requires subscription mode")
		}

		if pinned != nil {
			s.Connection = pinned.Connection
		} else {
			ref, err := l.activeConnection(ctx)
			if err != nil {
				return values, s, err
			}

			s.Connection = ref
		}
	}

	return values, s, nil
}

var errLoginRequired = errors.New("connect a ChatGPT account and retry")

func (l *Loop) activeConnection(ctx context.Context) (string, error) {
	if l.CodexConnection == nil {
		return "", errors.New("this build cannot run Codex tasks, select claude-code and its work model")
	}

	ref, err := l.CodexConnection(ctx)
	if err != nil {
		return "", errors.New("cannot read the ChatGPT connection, check the account and retry")
	}

	if ref == "" {
		return "", errLoginRequired
	}

	return ref, nil
}

// Only actions that can start a session need the active login. A saved
// reference still identifies an offline task for verification and forge work.
func (l *Loop) checkConnection(ctx context.Context, harness, saved string) error {
	if harness != HarnessCodex {
		return nil
	}

	ref, err := l.activeConnection(ctx)
	if err != nil {
		return err
	}

	if ref != saved {
		return errors.New("this task's ChatGPT registration was replaced, start a new task or cancel and restore this one to draft if eligible")
	}

	return nil
}

// ValidateReplay rejects an unusable selection before driving old shadows.
func (l *Loop) ValidateReplay(ctx context.Context, overrides map[string]string) error {
	_, err := l.ReplaySelection(ctx, overrides)

	return err
}

// ReplaySelection resolves the model roles and account once for all sources.
func (l *Loop) ReplaySelection(ctx context.Context, overrides map[string]string) (*Selection, error) {
	values, err := l.Store.Settings(ctx)
	if err != nil {
		return nil, err
	}

	fromCodex := values["harness"] == HarnessCodex

	values, selection, err := l.resolveSelection(ctx, values, overrides, nil)
	if err != nil {
		return nil, err
	}

	if l.UncheckedImage && selection.Harness == HarnessCodex {
		return nil, refuse("replay Codex tasks on the checked image, without --image")
	}

	if _, err := ReadSettings(values); err != nil {
		return nil, err
	}

	// Fail before cancelling older shadows if a requested return to Claude
	// has no usable credential in its remembered mode.
	if fromCodex && selection.Harness == HarnessClaudeCode {
		if _, ok, err := l.Vault.GetForMode(ctx, SecretEndpointCredential, selection.Mode); err != nil {
			return nil, err
		} else if !ok {
			return nil, refuse("configure a Claude Code endpoint credential before replaying with that harness")
		}
	}

	return selection, nil
}

// The private shadow carries only the opaque reference. Its presence, even
// when empty for Claude Code, distinguishes snapshots from old overrides.
const replayConnection = "replay_connection"

// ReplayOverrides preserves the effective roles and switches until the first
// claim, even if the operator changes defaults while a replay is running.
func (s *Selection) ReplayOverrides(project store.Project, changes map[string]string) map[string]string {
	out := map[string]string{replayConnection: s.Connection}
	s.apply(out)

	for k, on := range ProjectSwitches(project) {
		out[k] = strconv.FormatBool(on)
		if v, ok := changes[k]; ok {
			out[k] = v
		}
	}

	out["publish"] = "false"

	return out
}
