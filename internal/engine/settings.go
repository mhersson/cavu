package engine

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/store"
)

// Harness names are explicit selections, independent of the model name.
const (
	HarnessClaudeCode = "claude-code"
	HarnessCodex      = "codex"
)

var modelKeys = []string{keyModelWork, keyEffortWork, "model_review", "effort_review", "model_strong", "effort_strong"}

// OtherModels returns the inactive harness's explicit choices, leaving out
// fields that inherit from the work role.
func OtherModels(values map[string]string) map[string]string {
	other := HarnessCodex
	if values["harness"] == HarnessCodex {
		other = HarnessClaudeCode
	}

	models := map[string]string{}

	for _, k := range modelKeys {
		if v := values[other+"."+k]; v != "" {
			models[k] = v
		}
	}

	return models
}

// ApplySettings merges a settings patch without changing the inputs.
func ApplySettings(current, changes map[string]string) (map[string]string, error) {
	for _, k := range slices.Sorted(maps.Keys(changes)) {
		if err := checkValue(k, changes[k]); err != nil {
			return nil, refuse("%v", err)
		}
	}

	next := make(map[string]string, len(current)+len(changes))
	maps.Copy(next, current)
	maps.Copy(next, changes)

	harness := cmp.Or(next["harness"], HarnessClaudeCode)
	previous := cmp.Or(current["harness"], HarnessClaudeCode)
	switching := harness != previous

	// A Claude replay needs the original mode even while Codex is the default.
	if switching && harness == HarnessCodex {
		next["claude_endpoint_mode"] = current["endpoint_mode"]
	}

	if _, saved := current["claude_endpoint_mode"]; harness == HarnessClaudeCode && (saved || switching) {
		if _, explicit := changes["endpoint_mode"]; switching && !explicit {
			next["endpoint_mode"] = current["claude_endpoint_mode"]
			if next["endpoint_mode"] == "" {
				return nil, refuse("set endpoint_mode when selecting Claude Code for the first time")
			}
		}

		next["claude_endpoint_mode"] = next["endpoint_mode"]
	}

	if harness == HarnessCodex {
		if _, explicit := changes["endpoint_mode"]; switching && !explicit {
			next["endpoint_mode"] = "subscription"
		}

		if next["endpoint_mode"] != "subscription" {
			return nil, refuse("codex requires endpoint_mode subscription")
		}
	}

	if !switching {
		return next, nil
	}

	// The active harness owns the ordinary keys, including on existing
	// installations. Save raw overrides so a blank still follows work.
	for _, k := range modelKeys {
		next[previous+"."+k] = current[k]
		if _, explicit := changes[k]; !explicit {
			next[k] = current[harness+"."+k]
		}
	}

	if strings.TrimSpace(next[keyModelWork]) == "" {
		return nil, refuse("set a nonempty model_work for %s", harness)
	}

	if err := requireAgentSettings(next); err != nil {
		return nil, refuse("%v", err)
	}

	set := settingsReader{values: next}
	set.readAll()

	if set.err != nil {
		return nil, refuse("%v", set.err)
	}

	return next, nil
}

var ErrHarnessChanged = errors.New("the default harness changed, reload Settings before saving")

func (l *Loop) ChangeSettings(ctx context.Context, values, secrets map[string]string, credentials map[string]*NewCredential) error {
	return l.ChangeSettingsIfHarness(ctx, "", values, secrets, credentials)
}

// ChangeSettingsIfHarness guards a form's edits against a concurrent switch.
// Only an explicit Codex selection requires a login.
func (l *Loop) ChangeSettingsIfHarness(ctx context.Context, expected string, values, secrets map[string]string, credentials map[string]*NewCredential) error {
	if values["harness"] == HarnessCodex {
		if _, err := l.activeConnection(ctx); err != nil {
			return refuse("%v", err)
		}
	}

	return changeSettings(ctx, l.Store, l.Vault, expected, values, secrets, credentials)
}

// Check paths and seal secrets before taking SQLite's write lock.
func changeSettings(ctx context.Context, s Store, v *auth.Vault, expected string, values, secrets map[string]string, credentials map[string]*NewCredential) error {
	for k, value := range values {
		if err := checkInstancePath(k, value); err != nil {
			return refuse("%v", err)
		}
	}

	update := store.SettingsUpdate{Secrets: make(map[string][]byte)}
	if len(values) > 0 || expected != "" {
		update.Apply = func(current map[string]string) (map[string]string, error) {
			if expected != "" && expected != cmp.Or(current["harness"], HarnessClaudeCode) {
				return nil, ErrHarnessChanged
			}

			return ApplySettings(current, values)
		}
	}

	for name, value := range secrets {
		if value == "" {
			update.Secrets[name] = nil

			continue
		}

		sealed, err := v.Seal(value)
		if err != nil {
			return err
		}

		update.Secrets[name] = sealed
	}

	if err := prepareCredentials(v, credentials, &update); err != nil {
		return err
	}

	err := s.UpdateSettings(ctx, update)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
		return refuse("%v", err)
	}

	return err
}
