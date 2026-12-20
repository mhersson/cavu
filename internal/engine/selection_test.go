package engine_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A test connection and fake runner stand in for a connected ChatGPT account.
func (h *harness) selectCodex() {
	h.t.Helper()
	h.loop.CodexConnection = func(context.Context) (string, error) { return "conn-a", nil }
	require.NoError(h.t, h.store.UpdateSettings(h.t.Context(), store.SettingsUpdate{
		Apply: func(current map[string]string) (map[string]string, error) {
			return engine.ApplySettings(current, map[string]string{"harness": engine.HarnessCodex, "model_work": "beta"})
		},
	}))
}

// The fixture has only untagged events. Restore the pre-upgrade schema in
// its temporary database and let Open perform the actual migration.
func (h *harness) upgradeSelection() {
	h.t.Helper()
	path := filepath.Join(filepath.Dir(h.imagesDir), "cavu.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(h.t, err)
	_, err = db.ExecContext(h.t.Context(), "DROP TABLE legacy_agent_settings; ALTER TABLE secrets DROP COLUMN endpoint_mode; DELETE FROM schema_migrations WHERE version = 17")
	require.NoError(h.t, err)
	require.NoError(h.t, db.Close())

	upgraded, err := store.Open(h.t.Context(), path)
	require.NoError(h.t, err)
	require.NoError(h.t, upgraded.Close())
}

func TestUpgradeRetainsClaudeQuestionAndPullRequest(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()

	h.keyMode()
	h.set("effort_work", "high")
	h.set("model_review", "review-a")
	h.set("model_strong", "strong-a")
	h.set("effort_strong", "max")
	h.set("daily_budget_usd", "11")
	require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "original-credential"))

	question := h.task
	events := questionAnswered()
	h.seed(events[1 : len(events)-1]...)
	h.task = h.draft()
	h.startTask(h.task.ID)
	h.publishedRun()
	pr := h.task
	h.upgradeSelection()
	h.selectCodex()
	h.setCaps(map[string]string{"task_max_turns": "37", "task_budget_usd": "4"})
	require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "rotated-credential"))

	want := &engine.Selection{
		Harness: engine.HarnessClaudeCode, Mode: "key", Model: "model-a", Effort: "high",
		ReviewModel: "review-a", ReviewEffort: "high", StrongModel: "strong-a", StrongEffort: "max",
	}

	for _, id := range []int64{question.ID, pr.ID} {
		s, err := h.loop.Snapshot(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, s.Selection)
		assert.Equal(t, 37, s.Limits.Turns)
		assert.EqualValues(t, 4_000_000, s.Limits.TaskMicroUSD)
		assert.EqualValues(t, 11_000_000, s.Limits.DayMicroUSD)
	}

	saved, err := h.store.LegacyAgentSettings(ctx)
	require.NoError(t, err)
	assert.NotContains(t, saved, "endpoint_url")
	assert.NotContains(t, saved, "commit_email")
	assert.NotContains(t, saved, "daily_budget_usd")

	h.task = question
	h.add(0, engine.HumanAnswered, "user", `{"text":"8080"}`)
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)

	answer := h.lastCall("work")
	assert.Equal(t, engine.ModeAnswer, answer.work.Mode)
	assert.True(t, answer.work.Resume)

	h.task = pr
	h.withPublish()
	h.fixes("fix789")
	require.Equal(t, engine.StatusInReview, h.lookAt(checksFailed))
	fix := h.lastCall("work")
	assert.Equal(t, engine.ModeFixCI, fix.work.Mode)
	assert.True(t, fix.work.Resume)

	for _, c := range []call{answer, fix} {
		assert.Equal(t, engine.HarnessClaudeCode, c.cfg.Harness)
		assert.Equal(t, "key", c.cfg.Endpoint.Mode)
		assert.Equal(t, "rotated-credential", c.cfg.Endpoint.Credential)
		assert.Equal(t, "model-a", c.cfg.Agent.Model)
		assert.Equal(t, "review-a", c.cfg.Agent.Review.Model)
		assert.Equal(t, "strong-a", c.cfg.Agent.Strong.Model)
	}

	starts := h.runStarts()
	require.Len(t, starts, 2)
	assert.Equal(t, want, starts[1].Selection)

	for _, event := range h.recorded(pr.ID) {
		assert.NotContains(t, string(event.Payload), "rotated-credential")
		assert.NotContains(t, string(event.Payload), "gateway.example")
	}

	require.NoError(t, h.store.PutSecret(ctx, engine.SecretEndpointCredential, []byte("unreadable")))
	h.task = h.draft()
	h.startTask(h.task.ID)
	s, err := h.loop.Snapshot(ctx, h.task.ID)
	require.NoError(t, err)
	assert.Zero(t, s.Limits.DayMicroUSD)
	assert.Zero(t, s.Limits.TaskMicroUSD)
	assert.Equal(t, 37, s.Limits.Turns)

	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)

	cfg := h.lastCall("work").cfg
	assert.Equal(t, engine.HarnessCodex, cfg.Harness)
	assert.Equal(t, "conn-a", cfg.Connection)
	assert.Equal(t, "beta", cfg.Agent.Review.Model)
	assert.Empty(t, cfg.Endpoint.Credential)
	assert.Empty(t, cfg.Endpoint.URL)
	assert.Empty(t, cfg.Endpoint.AuthHeader)
}

func TestChangeDefaultDuringPrepareAndRestore(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	h.runner.progress = []engine.Progress{{Type: engine.AgentStarted, Payload: engine.AgentStartedPayload{Version: "2.3.4"}}}
	h.runner.onCall = func(c call) {
		if c.method == "prepare" {
			h.selectCodex()
		}
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	assert.Equal(t, engine.HarnessClaudeCode, h.lastCall("work").cfg.Harness)
	assert.Equal(t, "model-a", h.lastCall("work").cfg.Agent.Model)
	view, err := h.loop.View(ctx, h.task.ID, nil)
	require.NoError(t, err)
	require.NotNil(t, view.Agent)
	assert.Equal(t, engine.HarnessClaudeCode, view.Agent.Harness)
	assert.Equal(t, "model-a", view.Agent.Model)

	started := h.eventsOf(engine.AgentStarted)
	require.Len(t, started, 1)
	assert.Equal(t, "2.3.4", payloadOf[engine.AgentStartedPayload](t, started[0]).Version)
	require.NoError(t, h.loop.Cancel(ctx, h.task.ID))
	_, err = h.run(ctx)
	require.NoError(t, err)
	require.NoError(t, h.loop.Restore(ctx, h.task.ID))
	s, err := h.loop.Snapshot(ctx, h.task.ID)
	require.NoError(t, err)
	assert.Nil(t, s.Facts.Selection)
	assert.Equal(t, engine.HarnessCodex, s.Selection.Harness)

	view, err = h.loop.View(ctx, h.task.ID, nil)
	require.NoError(t, err)
	assert.Nil(t, view.Agent)
}

func TestFirstCodexRunWaitsForLoginWithoutFaultRetries(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.loop.CodexConnection = func(context.Context) (string, error) { return "", nil }
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)

	snap, err := h.loop.Snapshot(ctx, h.task.ID)
	require.NoError(t, err)
	require.Zero(t, snap.Facts.Faults)
	require.Equal(t, engine.KindNone, engine.Decide(snap).Kind)
	require.Empty(t, h.runner.callsOf("prepare"))

	h.loop.CodexConnection = func(context.Context) (string, error) { return "conn-a", nil }
	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	require.Len(t, h.runner.callsOf("prepare"), 1)
}

func TestCodexResumeRequiresOriginalConnection(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()

	h.selectCodex()
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Which port?"}}}}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, "conn-a", h.runStarts()[0].Selection.Connection)

	h.loop.CodexConnection = func(context.Context) (string, error) { return "conn-b", nil }
	h.add(0, engine.HumanAnswered, "user", `{"text":"8080"}`)
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	assert.Equal(t, engine.StopSandbox, h.lastStop().Reason)
	assert.Len(t, h.runner.callsOf("work"), 1)

	h.selectCodex()
	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	assert.Equal(t, "conn-a", h.lastCall("work").cfg.Connection)
	assert.True(t, h.lastCall("work").work.Resume)
}

func TestBatchMembersSelectAtTheirOwnFirstRun(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(2)
	h.loop.CodexConnection = func(context.Context) (string, error) { return "conn-a", nil }
	gate := h.gate("prepare")
	s := h.schedule(nil)
	h.eventually(func() bool { return len(gate.held("prepare")) == 1 })
	require.NoError(t, s.stop())
	h.selectCodex()
	gate.free("prepare")

	again := h.schedule(nil)
	h.eventually(func() bool { return h.inReview(b.Tasks...) })
	require.NoError(t, again.stop())
	require.Empty(t, again.errs())

	view, err := h.loop.BatchView(t.Context(), b.ID, nil)
	require.NoError(t, err)
	require.Len(t, view.Tasks, 2)

	for i, want := range []string{engine.HarnessClaudeCode, engine.HarnessCodex} {
		a := view.Tasks[i].Agent
		require.NotNil(t, a)
		assert.Equal(t, want, a.Harness)

		f := engine.Reduce(h.recorded(b.Tasks[i]))
		require.NotNil(t, f.Selection)
		assert.Equal(t, want, f.Selection.Harness)
		assert.Equal(t, f.Selection.Model, a.Model)
		assert.Equal(t, f.Selection.StrongEffort, a.StrongEffort)
		assert.Equal(t, f.Selection.ReviewModel, a.ReviewModel)
	}
}

func TestLegacyQuestionWithoutModelStopsBeforeResuming(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	events := questionAnswered()
	h.seed(events[1:]...)
	h.set("model_work", "")
	h.upgradeSelection()
	h.selectCodex()
	status, err := h.run(ctx)
	require.NoError(t, err)
	assert.Equal(t, engine.StatusBlocked, status)
	assert.Equal(t, engine.StopSandbox, h.lastStop().Reason)
	assert.Empty(t, h.runner.callsOf("work"))
	view, err := h.loop.View(ctx, h.task.ID, nil)
	require.NoError(t, err)
	assert.Nil(t, view.Agent)
}

func TestClaudeCredentialNeverCrossesModes(t *testing.T) {
	for _, history := range []string{"legacy", "tagged"} {
		for _, mode := range []string{"subscription", "key"} {
			t.Run(history+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				h := newHarness(t)
				h.keyMode()
				h.set("endpoint_mode", mode)
				require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "first-credential"))

				if history == "legacy" {
					events := questionAnswered()
					h.seed(events[1 : len(events)-1]...)
					h.upgradeSelection()
				} else {
					h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Which port?"}}}}
					status, err := h.run(ctx)
					require.NoError(t, err)
					require.Equal(t, engine.StatusBlocked, status)
				}

				before := len(h.runner.callsOf("work"))
				other := map[string]string{"subscription": "key", "key": "subscription"}[mode]
				require.NoError(t, h.loop.ChangeSettings(ctx, map[string]string{"endpoint_mode": other}, map[string]string{engine.SecretEndpointCredential: "second-credential"}, nil))
				require.NoError(t, h.loop.Answer(ctx, h.task.ID, "8080"))
				status, err := h.run(ctx)
				require.NoError(t, err)
				assert.Equal(t, engine.StatusBlocked, status)
				assert.Equal(t, engine.StopSandbox, h.lastStop().Reason)
				assert.Len(t, h.runner.callsOf("work"), before)
				require.NoError(t, h.loop.ChangeSettings(ctx, map[string]string{"endpoint_mode": mode}, nil, nil))
				_, err = h.loop.BuildRunConfig(ctx, h.task, store.Run{}, nil)
				require.Error(t, err, "changing the mode alone cannot reclassify the last credential")
				require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "rotated-credential"))
				require.NoError(t, h.loop.Retry(ctx, h.task.ID))
				status, err = h.run(ctx)
				require.NoError(t, err)
				assert.Equal(t, engine.StatusInReview, status)
				assert.Equal(t, "rotated-credential", h.lastCall("work").cfg.Endpoint.Credential)
			})
		}
	}
}

func TestDisconnectedTaskCanVerifyPublishAndObserveMerge(t *testing.T) {
	for _, ref := range []string{"", "another-account"} {
		t.Run("connection-"+ref, func(t *testing.T) {
			h := newHarness(t)
			h.selectCodex()
			h.runner.onCall = func(c call) {
				if c.method == "work" {
					h.loop.CodexConnection = func(context.Context) (string, error) { return ref, nil }
				}
			}
			h.watching()
			assert.Len(t, h.runner.callsOf("verify"), 1)
			assert.Len(t, h.runner.callsOf("publish"), 1)
			assert.Equal(t, engine.StatusDone, h.lookAt(engine.Observation{State: engine.PRMerged, Head: "head456", Checks: engine.ChecksNone}))
		})
	}
}

func TestRedactionCannotEraseTheHarnessClaim(t *testing.T) {
	h := newHarness(t)
	h.selectCodex()
	require.NoError(t, h.vault.Set(t.Context(), engine.SecretForgeToken, "selection"))
	status, err := h.run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, engine.StatusBlocked, status)
	assert.Empty(t, h.eventsOf(engine.RunStarted))
	assert.Empty(t, h.runner.callsOf("prepare"))
}

func TestClaudeModeChangeAfterWorkDoesNotBlockPublication(t *testing.T) {
	for _, step := range []string{"work", "verify"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t)
			h.keyMode()
			require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "old-gateway-key"))
			h.runner.onCall = func(c call) {
				if c.method == step {
					require.NoError(t, h.loop.ChangeSettings(ctx, map[string]string{
						"endpoint_mode": "subscription", "endpoint_url": "", "endpoint_auth_header": "",
					}, map[string]string{engine.SecretEndpointCredential: "new-subscription-token"}, nil))
				}
			}
			h.watching()

			for _, method := range []string{"verify", "export", "publish"} {
				c := h.lastCall(method).cfg
				assert.True(t, c.WithoutModel)
				assert.Empty(t, c.Endpoint.Credential)
			}
		})
	}
}

func TestInvalidSelectionCannotInheritClaudePausesOrCosts(t *testing.T) {
	for _, invalid := range []string{"override", "mode"} {
		t.Run(invalid, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t)
			h.keyMode()
			h.set("task_budget_usd", "1")
			h.set("daily_budget_usd", "1")

			if invalid == "override" {
				h.task.Overrides = map[string]string{"harness": engine.HarnessCodex}
				require.NoError(t, h.store.UpdateTask(ctx, h.task))
			} else {
				h.set("harness", engine.HarnessCodex)
			}

			h.loop.Paused = func(int64, *engine.Selection) engine.Pause { return engine.Pause{EndpointTask: 100} }
			s, err := h.loop.Snapshot(ctx, h.task.ID)
			require.NoError(t, err)
			assert.Zero(t, s.Pause)
			assert.Zero(t, s.Limits.TaskMicroUSD)
			assert.Zero(t, s.Limits.DayMicroUSD)

			status, err := h.run(ctx)
			require.NoError(t, err)
			assert.Equal(t, engine.StatusBlocked, status)
			assert.Equal(t, engine.StopSandbox, h.lastStop().Reason)
			assert.Empty(t, h.runner.callsOf("prepare"))
		})
	}
}

func TestReplaySelectionStaysWithTheAccountAndRoles(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.set("model_review", "review-b")
	h.set("effort_work", "high")
	h.set("effort_strong", "low")

	selection, err := h.loop.ReplaySelection(ctx, nil)
	require.NoError(t, err)

	overrides := selection.ReplayOverrides(h.project(), map[string]string{"web_tools": "true", "publish": "true"})
	assert.Equal(t, "false", overrides["publish"])

	require.NoError(t, h.loop.ChangeSettings(ctx, map[string]string{"harness": engine.HarnessClaudeCode, "model_work": "other", "endpoint_mode": "subscription"}, nil, nil))
	cfg, err := h.loop.BuildRunConfig(ctx, h.task, store.Run{}, overrides)
	require.NoError(t, err)
	assert.Equal(t, engine.HarnessCodex, cfg.Harness)
	assert.Equal(t, "conn-a", cfg.Connection)
	assert.Equal(t, "beta", cfg.Agent.Model)
	assert.Equal(t, "review-b", cfg.Agent.Review.Model)
	assert.Equal(t, "high", cfg.Agent.Review.Effort)
	assert.Equal(t, "low", cfg.Agent.Strong.Effort)
	assert.True(t, cfg.Agent.WebTools)
	assert.Empty(t, cfg.Endpoint.Credential)

	h.loop.CodexConnection = func(context.Context) (string, error) { return "different", nil }
	_, err = h.loop.BuildRunConfig(ctx, h.task, store.Run{}, overrides)
	require.Error(t, err)

	overrides["replay_connection"] = ""
	_, err = h.loop.BuildRunConfig(ctx, h.task, store.Run{}, overrides)
	require.Error(t, err)
}

func TestReplaySelectionRetainsClaudeMode(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()

	h.keyMode()
	require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "key-test-credential"))
	picked, err := h.loop.ReplaySelection(ctx, map[string]string{"model_work": "reviewed"})
	require.NoError(t, err)
	h.selectCodex()
	cfg, err := h.loop.BuildRunConfig(ctx, h.task, store.Run{}, picked.ReplayOverrides(h.project(), nil))
	require.NoError(t, err)
	assert.Equal(t, engine.HarnessClaudeCode, cfg.Harness)
	assert.Equal(t, "reviewed", cfg.Agent.Model)
	assert.Equal(t, "key", cfg.Endpoint.Mode)
	assert.Equal(t, "key-test-credential", cfg.Endpoint.Credential)
	assert.Empty(t, cfg.Connection)
}

func TestReplayBackToClaudeChecksItsCredential(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.keyMode()
	h.set("model_review", "saved-review")
	h.set("effort_work", "high")
	h.selectCodex()

	change := map[string]string{"harness": engine.HarnessClaudeCode, "model_work": "model-b"}
	_, err := h.loop.ReplaySelection(ctx, change)
	require.Error(t, err)
	require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "key-example"))
	_, err = h.loop.ReplaySelection(ctx, map[string]string{"harness": engine.HarnessClaudeCode})
	require.ErrorIs(t, err, engine.ErrRefused)
	picked, err := h.loop.ReplaySelection(ctx, change)
	require.NoError(t, err)
	assert.Equal(t, "model-b", picked.ReviewModel)
	assert.Empty(t, picked.Effort)
	require.NoError(t, h.loop.ChangeSettings(ctx, map[string]string{"harness": engine.HarnessClaudeCode, "model_work": "model-a", "endpoint_mode": "subscription"}, nil, nil))
	h.selectCodex()
	_, err = h.loop.ReplaySelection(ctx, change)
	require.Error(t, err)
}
