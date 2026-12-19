package replay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/replay"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRunner answers from queues, then with a success, and records what it saw.
type fakeRunner struct {
	mu         sync.Mutex
	configs    []engine.RunConfig
	modes      []string
	works      []engine.WorkResult
	verifies   []engine.VerifyResult
	reviews    []engine.ReviewResult
	releases   []release
	beforeWork func(c engine.RunConfig)
	duringWork func(n int) // runs inside the nth Work call, counted from 1
}

// release is one Release call.
type release struct {
	runID  int64
	remove engine.Remove
}

func (r *fakeRunner) Prepare(_ context.Context, c engine.RunConfig) (engine.PrepareResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.configs = append(r.configs, c)

	return engine.PrepareResult{BaseCommit: c.Repo.BaseCommit, Baseline: "passed"}, nil
}

func (r *fakeRunner) Work(ctx context.Context, c engine.RunConfig, w engine.WorkRequest, add func(engine.Progress)) (engine.WorkResult, error) {
	if r.beforeWork != nil {
		r.beforeWork(c)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.modes = append(r.modes, w.Mode)

	add(engine.Progress{Type: engine.AgentStarted, Payload: engine.AgentStartedPayload{Version: "1.2.3"}})

	if r.duringWork != nil {
		r.duringWork(len(r.modes))
	}

	if err := ctx.Err(); err != nil {
		return engine.WorkResult{}, err
	}

	if len(r.works) == 0 {
		return engine.WorkResult{Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head", Title: "Done", Turns: 1}, nil
	}

	res := r.works[0]
	r.works = r.works[1:]

	return res, nil
}

func (r *fakeRunner) Verify(context.Context, engine.RunConfig) (engine.VerifyResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.verifies) == 0 {
		return engine.VerifyResult{Result: engine.ResultPassed, Command: "make test"}, nil
	}

	res := r.verifies[0]
	r.verifies = r.verifies[1:]

	return res, nil
}

func (r *fakeRunner) Review(_ context.Context, _ engine.RunConfig, _ engine.ReviewRequest, add func(engine.Progress)) (engine.ReviewResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	add(engine.Progress{Type: engine.AgentStarted, Payload: engine.AgentStartedPayload{Version: "1.2.4"}})

	if len(r.reviews) > 0 {
		res := r.reviews[0]
		r.reviews = r.reviews[1:]

		return res, nil
	}

	return engine.ReviewResult{Outcome: engine.ReviewReviewed, Asked: engine.Verdict{Pass: true}, Built: engine.Verdict{Pass: true}}, nil
}

func (r *fakeRunner) Export(_ context.Context, c engine.RunConfig, _ string) (engine.ExportResult, error) {
	return engine.ExportResult{HeadCommit: "head", Diff: fmt.Appendf(nil, "diff of task %d", c.TaskID), FilesChanged: 1}, nil
}

// Publish is not scripted: the fake does not publish.
func (r *fakeRunner) Publish(context.Context, engine.RunConfig, engine.PublishRequest) (engine.PublishResult, error) {
	return engine.PublishResult{}, errors.New("fake: the runner does not publish")
}

var errNoPullRequest = errors.New("fake: no pull request")

// Observe, Ready, Reply and Describe are not scripted: a shadow never publishes, so it has no pull request.
func (r *fakeRunner) Observe(context.Context, engine.RunConfig, int) (engine.Observation, error) {
	return engine.Observation{}, errNoPullRequest
}

func (r *fakeRunner) Ready(context.Context, engine.RunConfig, string) error { return errNoPullRequest }

func (r *fakeRunner) Reply(context.Context, engine.RunConfig, int, string) error {
	return errNoPullRequest
}

func (r *fakeRunner) Describe(context.Context, engine.RunConfig, int, string) error {
	return errNoPullRequest
}

func (r *fakeRunner) RemoveProject(context.Context, engine.RunRef) error { return nil }

func (r *fakeRunner) Release(_ context.Context, ref engine.RunRef, remove engine.Remove) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.releases = append(r.releases, release{ref.RunID, remove})

	return nil
}

func (r *fakeRunner) CheckEnvironment(context.Context, engine.RunConfig) (engine.PrepareResult, string, error) {
	return engine.PrepareResult{}, "", nil
}

func (r *fakeRunner) NewIssues(context.Context, engine.IssueQuery) (engine.IssueList, error) {
	return engine.IssueList{}, nil
}

func (r *fakeRunner) Screen(context.Context, engine.ScreenConfig) (engine.ScreenResult, error) {
	return engine.ScreenResult{Outcome: engine.ScreenPass}, nil
}

type env struct {
	store   *store.Store
	loop    *engine.Loop
	runner  *fakeRunner
	project store.Project
}

func newEnv(t *testing.T) *env {
	t.Helper()

	ctx := t.Context()

	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "cavu.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	v, err := auth.NewVault(s, bytes.Repeat([]byte{7}, auth.MasterKeyLen))
	require.NoError(t, err)

	for k, val := range map[string]string{
		"instance_id": "inst-1", "endpoint_mode": "subscription", "model_work": "model-a",
		"commit_name": "CAVU", "commit_email": "cavu@example.com",
	} {
		require.NoError(t, s.SetSetting(ctx, k, val))
	}

	// The readiness turn is off: only the tests that turn it on are about it.
	p, err := s.CreateProject(ctx, store.Project{
		Name: "web", RepoURL: "https://example.com/web.git", BaseBranch: "main",
		SetupCommand: "make setup", VerifyCommand: "make test", Baseline: &store.Baseline{Commit: "tip", Passed: true},
		Switches: map[string]bool{"readiness": false},
	})
	require.NoError(t, err)

	r := &fakeRunner{}

	// A clock that moves one second per reading makes durations exact.
	var (
		mu sync.Mutex
		at = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	)

	tick := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		at = at.Add(time.Second)

		return at
	}

	return &env{
		store: s, runner: r, project: p,
		loop: &engine.Loop{Store: s, Vault: v, Runner: r, Now: tick, DataDir: t.TempDir(), Image: "cavu-sandbox:test"},
	}
}

func (e *env) task(t *testing.T, title string, reference bool, base string) store.Task {
	t.Helper()

	task, err := e.store.CreateTask(t.Context(), store.Task{
		ProjectID: e.project.ID, Title: title, Body: "body of " + title, Requester: "ann",
		BaseCommit: base, Reference: reference,
	})
	require.NoError(t, err)

	return task
}

func (e *env) shadows(t *testing.T) []store.Task {
	t.Helper()

	all, err := e.store.Tasks(t.Context(), true)
	require.NoError(t, err)

	var out []store.Task

	for _, task := range all {
		if task.ReplayID != 0 {
			out = append(out, task)
		}
	}

	return out
}

// drive drives the shadow until it rests, as a scheduler would.
func (e *env) drive(ctx context.Context, taskID int64) (engine.Status, error) {
	return e.loop.RunTask(ctx, taskID)
}

func (e *env) run(t *testing.T, c replay.Config) (store.Replay, []store.ReplayItem, string) {
	t.Helper()

	var out bytes.Buffer

	r, err := replay.Run(t.Context(), e.store, e.loop, c, e.drive, &out)
	require.NoError(t, err)

	items, err := e.store.ReplayItems(t.Context(), r.ID)
	require.NoError(t, err)

	return r, items, out.String()
}

func TestReplayRunsEveryReferenceTask(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	a := e.task(t, "first", true, "aaa")
	b := e.task(t, "second", true, "bbb")
	e.task(t, "plain", false, "ccc")
	e.task(t, "never prepared", true, "")

	r, items, out := e.run(t, replay.Config{Name: "baseline"})

	shadows := e.shadows(t)
	require.Len(t, shadows, 2)
	assert.Equal(t, 2, strings.Count(out, "\n"), "one progress line per item")
	require.NotNil(t, r.EndedAt)

	prev, ok, err := e.store.PreviousReplay(t.Context(), r.ID+1)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, r.ID, prev.ID)
	assert.Equal(t, e.loop.Image, prev.Image)

	for i, src := range []store.Task{a, b} {
		sh := shadows[i]
		assert.Equal(t, r.ID, sh.ReplayID)
		assert.False(t, sh.Reference)
		assert.Equal(t, src.BaseCommit, sh.BaseCommit)
		assert.Equal(t, src.Title, sh.Title)
		assert.Equal(t, src.Body, sh.Body)
		assert.Equal(t, src.Requester, sh.Requester)
		assert.Equal(t, src.ProjectID, sh.ProjectID)
		assert.Equal(t, src.ID, items[i].SourceTaskID)
		assert.Equal(t, sh.ID, items[i].TaskID)
	}
}

func TestReplaySelectsItsOwnHarness(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.loop.CodexConnection = func(context.Context) (string, error) { return "connection-1", nil }

	for k, v := range map[string]string{
		"endpoint_mode": "key", "endpoint_url": "https://gateway.example", "endpoint_auth_header": "bearer",
		"task_budget_usd": "5", "model_review": "other", "effort_strong": "high",
	} {
		require.NoError(t, e.store.SetSetting(ctx, k, v))
	}

	// Any attempt to open the inactive Claude credential would fail.
	require.NoError(t, e.store.PutSecret(ctx, engine.SecretEndpointCredential, []byte("invalid ciphertext")))

	before, err := e.store.Settings(ctx)
	require.NoError(t, err)

	e.runner.duringWork = func(_ int) {
		current, err := e.store.Settings(ctx)
		require.NoError(t, err)
		assert.Equal(t, before, current)
	}

	r, items, out := e.run(t, replay.Config{Name: "other", Harness: engine.HarnessCodex, Model: "model-b", Effort: "low", Review: new(false)})
	require.Len(t, e.runner.configs, 1)
	c := e.runner.configs[0]
	assert.Equal(t, engine.HarnessCodex, c.Harness)
	assert.Equal(t, "connection-1", c.Connection)
	assert.Equal(t, "subscription", c.Endpoint.Mode)
	assert.Empty(t, c.Endpoint.Credential)
	assert.Empty(t, c.Endpoint.URL)
	assert.Empty(t, c.Endpoint.AuthHeader)
	assert.False(t, c.Budget.Capped)
	assert.Equal(t, "model-b", c.Agent.Review.Model)
	assert.Equal(t, "low", c.Agent.Strong.Effort)
	assert.Equal(t, map[string]string{"harness": "codex", "model_work": "model-b", "effort_work": "low", "review": "false"}, r.Config)
	assert.Subset(t, e.shadows(t)[0].Overrides, r.Config)

	require.Len(t, items, 1)
	i := items[0]
	assert.Equal(t, c.Harness, i.Harness)
	assert.Equal(t, c.Endpoint.Mode, i.Mode)
	assert.Equal(t, []string{"1.2.3"}, i.Versions)
	assert.Equal(t, []string{"model-b", "model-b", "model-b"}, []string{i.Model, i.ReviewModel, i.StrongModel})
	assert.Equal(t, []string{"low", "low", "low"}, []string{i.Effort, i.ReviewEffort, i.StrongEffort})
	assert.Equal(t, map[string]bool{
		"continuations": true, "verify_fix": true, "web_tools": false, "publish": false,
		"readiness": false, "screen": true, "review": false,
	}, i.Switches)

	data, err := json.Marshal([]any{r, items})
	require.NoError(t, err)

	for _, secret := range []string{c.Connection, "gateway.example", "invalid ciphertext"} {
		assert.NotContains(t, string(data), secret)
		assert.NotContains(t, out, secret)
	}

	after, err := e.store.Settings(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestReplayFreezesTheSelectionForEverySource(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.task(t, "two", true, "bbb")
	e.loop.CodexConnection = func(context.Context) (string, error) { return "connection-1", nil }
	require.NoError(t, e.loop.ChangeSettings(ctx, map[string]string{
		"model_review": "review-a", "effort_review": "low", "model_strong": "strong-a", "effort_strong": "high",
	}, nil, nil))

	e.runner.duringWork = func(n int) {
		if n == 1 {
			require.NoError(t, e.loop.ChangeSettings(ctx, map[string]string{
				"harness": engine.HarnessCodex, "model_work": "model-b",
			}, nil, nil))
			e.project.Switches["review"] = false
			require.NoError(t, e.store.UpdateProject(ctx, e.project))
		}
	}

	_, items, _ := e.run(t, replay.Config{Name: "same"})
	require.Len(t, items, 2)
	require.Len(t, e.runner.configs, 2)

	for n, i := range items {
		assert.Equal(t, engine.HarnessClaudeCode, e.runner.configs[n].Harness)
		assert.Equal(t, engine.HarnessClaudeCode, i.Harness)
		assert.Equal(t, "model-a", i.Model)
		assert.Equal(t, "review-a", i.ReviewModel)
		assert.Equal(t, "low", i.ReviewEffort)
		assert.Equal(t, "strong-a", i.StrongModel)
		assert.Equal(t, "high", i.StrongEffort)
		assert.True(t, i.Switches["review"])
		assert.False(t, i.Switches["publish"])
		assert.Equal(t, engine.ReviewReviewed, i.Review)
	}
}

func TestReplayAlongsideAnOrdinaryTask(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	e := newEnv(t)
	e.task(t, "reference", true, "aaa")
	ordinary := e.task(t, "ordinary", false, "")
	require.NoError(t, e.loop.Start(ctx, ordinary.ID))

	e.loop.CodexConnection = func(context.Context) (string, error) { return "connection-1", nil }
	started, release := make(chan struct{}), make(chan struct{})
	e.runner.works = []engine.WorkResult{
		{Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head", Title: "Done"},
		{Outcome: engine.OutcomeBlocked, Questions: []string{"which?"}},
	}
	e.runner.beforeWork = func(c engine.RunConfig) {
		if c.TaskID == ordinary.ID {
			close(started)

			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}

	done := make(chan error, 1)

	go func() {
		_, err := e.drive(ctx, ordinary.ID)
		done <- err
	}()

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	_, items, _ := e.run(t, replay.Config{Name: "other", Harness: engine.HarnessCodex, Model: "model-b"})

	close(release)
	require.NoError(t, <-done)
	require.Len(t, items, 1)

	live := engine.Reduce(e.events(t, ordinary.ID))
	require.NotNil(t, live.Selection)
	shadow := engine.Reduce(e.events(t, items[0].TaskID))
	require.NotNil(t, shadow.Selection)
	assert.Equal(t, engine.StatusBlocked, engine.StatusOf(live))
	assert.Equal(t, engine.HarnessClaudeCode, live.Selection.Harness)
	assert.Equal(t, "model-a", live.Selection.Model)
	assert.Empty(t, live.Selection.Connection)
	assert.Equal(t, engine.HarnessCodex, shadow.Selection.Harness)
	assert.Equal(t, "model-b", shadow.Selection.Model)
	assert.Equal(t, "connection-1", shadow.Selection.Connection)
}

func TestReplayRejectsHarnessBeforeTouchingShadows(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	old, err := e.store.CreateReplay(ctx, store.Replay{Name: "old"})
	require.NoError(t, err)
	shadow, err := e.store.CreateTask(ctx, store.Task{ProjectID: e.project.ID, Title: "original", ReplayID: old.ID, BaseCommit: "aaa"})
	require.NoError(t, err)
	require.NoError(t, e.loop.Start(ctx, shadow.ID))

	rejected := func(c replay.Config) {
		t.Helper()

		_, err := replay.Run(ctx, e.store, e.loop, c, e.drive, io.Discard)
		require.Error(t, err)
	}
	rejected(replay.Config{Name: "invalid", Harness: "unknown", Model: "model-b"})
	rejected(replay.Config{Name: "unavailable", Harness: engine.HarnessCodex, Model: "model-b"})

	e.loop.CodexConnection = func(context.Context) (string, error) { return "connection-1", nil }

	rejected(replay.Config{Name: "missing-model", Harness: engine.HarnessCodex})

	e.loop.UncheckedImage = true

	rejected(replay.Config{Name: "unchecked", Harness: engine.HarnessCodex, Model: "model-b"})

	require.NoError(t, e.store.SetSetting(ctx, "harness", engine.HarnessCodex))
	rejected(replay.Config{Name: "default-unchecked"})

	e.loop.UncheckedImage = false
	e.loop.CodexConnection = nil

	rejected(replay.Config{Name: "default-unavailable"})

	e.loop.CodexConnection = func(context.Context) (string, error) { return "", errors.New("offline") }

	rejected(replay.Config{Name: "default-disconnected", Model: "model-b"})
	require.NoError(t, e.store.SetSetting(ctx, "harness", "unknown"))
	rejected(replay.Config{Name: "default-invalid"})

	assert.Empty(t, e.runner.configs)
	assert.Len(t, e.shadows(t), 1)
	assert.Equal(t, engine.StatusQueued, engine.StatusOf(engine.Reduce(e.events(t, shadow.ID))))
	next, err := e.store.CreateReplay(ctx, store.Replay{Name: "next"})
	require.NoError(t, err)
	assert.Equal(t, old.ID+1, next.ID)
}

func TestReplayAppliesOverrides(t *testing.T) {
	t.Parallel()

	t.Run("model, effort and web tools reach the run", func(t *testing.T) {
		t.Parallel()

		e := newEnv(t)
		e.task(t, "one", true, "aaa")

		r, _, _ := e.run(t, replay.Config{Name: "x", Model: "model-b", Effort: "high", WebTools: new(true)})

		require.Len(t, e.runner.configs, 1)
		assert.Equal(t, "model-b", e.runner.configs[0].Agent.Model)
		assert.Equal(t, "high", e.runner.configs[0].Agent.Effort)
		assert.True(t, e.runner.configs[0].Agent.WebTools)
		assert.Equal(t, map[string]string{"model_work": "model-b", "effort_work": "high", "web_tools": "true"}, r.Config)
	})

	t.Run("an empty config overrides nothing", func(t *testing.T) {
		t.Parallel()

		e := newEnv(t)
		e.task(t, "one", true, "aaa")

		r, _, _ := e.run(t, replay.Config{Name: "x"})

		assert.Equal(t, "model-a", e.runner.configs[0].Agent.Model)
		assert.False(t, e.runner.configs[0].Agent.WebTools)
		assert.Empty(t, r.Config)
	})

	t.Run("verify_fix off stops a failed verify", func(t *testing.T) {
		t.Parallel()

		e := newEnv(t)
		e.task(t, "one", true, "aaa")
		e.runner.verifies = []engine.VerifyResult{{Result: engine.ResultFailed, Command: "make test", Output: "red"}}

		_, items, _ := e.run(t, replay.Config{Name: "x", VerifyFix: new(false)})

		assert.NotContains(t, e.runner.modes, engine.ModeFixVerify)
		assert.Equal(t, "verify_failed", items[0].Stop)
		assert.Equal(t, "false", e.shadows(t)[0].Overrides["verify_fix"])
	})

	t.Run("verify_fix on tries a fix", func(t *testing.T) {
		t.Parallel()

		e := newEnv(t)
		e.task(t, "one", true, "aaa")
		e.runner.verifies = []engine.VerifyResult{{Result: engine.ResultFailed, Command: "make test", Output: "red"}}

		_, items, _ := e.run(t, replay.Config{Name: "x", VerifyFix: new(true)})

		assert.Contains(t, e.runner.modes, engine.ModeFixVerify)
		assert.Empty(t, items[0].Stop)
	})

	t.Run("continuations off stops an unfinished session", func(t *testing.T) {
		t.Parallel()

		e := newEnv(t)
		e.task(t, "one", true, "aaa")
		e.runner.works = []engine.WorkResult{{Outcome: engine.OutcomeUnfinished, Turns: 2}}

		_, items, _ := e.run(t, replay.Config{Name: "x", Continuations: new(false)})

		assert.NotContains(t, e.runner.modes, engine.ModeContinue)
		assert.NotEmpty(t, items[0].Stop)
		assert.Equal(t, "false", e.shadows(t)[0].Overrides["continuations"])
	})
}

func TestReplayRecordsItems(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	src := e.task(t, "one", true, "aaa")
	e.runner.works = []engine.WorkResult{{
		Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head", Title: "Done", Turns: 4, CostEstimateUSD: 0.5,
		Usage: []store.Usage{
			{Source: "agent", Model: "model-a", Input: 10, Output: 5, CacheRead: 100, CacheWrite: 20, CostEstimateUSD: 0.25},
			{Source: "proxy", Model: "model-a", Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, CostEstimateUSD: 0.5},
		},
	}}

	_, items, _ := e.run(t, replay.Config{Name: "x"})

	require.Len(t, items, 1)
	sh := e.shadows(t)[0]
	got := items[0]

	assert.Equal(t, src.ID, got.SourceTaskID)
	assert.Equal(t, engine.ResultPassed, got.Verify)
	assert.Empty(t, got.Stop)
	assert.Zero(t, got.Asked)
	assert.Equal(t, 4, got.Turns)
	assert.Equal(t, int64(145), got.Tokens)
	assert.InDelta(t, 0.75, got.CostEstimateUSD, 1e-9)

	diff, err := os.ReadFile(got.DiffPath)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("diff of task %d", sh.ID), string(diff), "the item points at the shadow task's diff")

	evs, err := e.store.Events(t.Context(), sh.ID, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, evs[len(evs)-1].At.Sub(evs[0].At), got.Duration)
	assert.Positive(t, got.Duration)
}

func TestReplayCountsARejectedVerdictThatTriggersAFix(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.runner.reviews = []engine.ReviewResult{{
		Outcome: engine.ReviewReviewed, Asked: engine.Verdict{Reason: "missing behavior"}, Built: engine.Verdict{Pass: true},
	}}
	_, items, _ := e.run(t, replay.Config{Name: "missing"})
	require.Len(t, items, 1)
	assert.Contains(t, e.runner.modes, engine.ModeFixReview)
	assert.Equal(t, 1, items[0].OpenFindings)
	assert.Equal(t, 1, items[0].Findings)
}

func TestReplayRecordsTheDrivingServerAndReviewRounds(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.runner.works = []engine.WorkResult{
		{Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head1"},
		{Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head2"},
	}
	e.runner.reviews = []engine.ReviewResult{
		{Outcome: engine.ReviewReviewed, Findings: []engine.Finding{{Severity: engine.SeverityImportant}, {Severity: engine.SeverityMinor}}},
		{Outcome: engine.ReviewReviewed, Addressed: []bool{true}, Findings: []engine.Finding{{Severity: engine.SeverityMinor}}},
	}
	server := &engine.Loop{Store: e.store, Runner: e.runner, Vault: e.loop.Vault, Now: e.loop.Now, DataDir: e.loop.DataDir, Image: "cavu-sandbox:server"}
	r, err := replay.Run(ctx, e.store, e.loop, replay.Config{Name: "server"}, server.RunTask, io.Discard)
	require.NoError(t, err)

	items, err := e.store.ReplayItems(ctx, r.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	i := items[0]
	assert.Equal(t, server.Image, i.Image)
	assert.Equal(t, []string{"1.2.3", "1.2.4"}, i.Versions)
	assert.Equal(t, engine.ReviewReviewed, i.Review)
	assert.Equal(t, 3, i.Findings)
	assert.Zero(t, i.OpenFindings)
	assert.Equal(t, engine.Reduce(e.events(t, i.TaskID)).SessionTime, i.Active)
	assert.Positive(t, i.Active)
	assert.Less(t, i.Active, i.Duration)
}

func TestReplayKeepsUnpricedAdmissionsWithoutUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.loop.CodexConnection = func(context.Context) (string, error) { return "connection-1", nil }
	e.runner.beforeWork = func(c engine.RunConfig) {
		require.NoError(t, e.loop.BindThread(ctx, c.Claim, "", "worker"))
		require.NoError(t, e.loop.ReserveInference(ctx, c.Claim, 1))
		require.NoError(t, e.loop.ReserveInference(ctx, c.Claim, 2))
	}
	_, items, _ := e.run(t, replay.Config{Name: "unpriced", Harness: engine.HarnessCodex, Model: "model-b", Review: new(false)})
	require.Len(t, items, 1)
	assert.Equal(t, 2, items[0].Turns)
	assert.Equal(t, 1, items[0].CostMissingSessions)
}

func TestReplayCountsUnpricedTokensOnceAndKeepsPaidCosts(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.runner.works = []engine.WorkResult{{
		Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head", CostMissing: true,
		Usage: []store.Usage{
			{Source: "subscription", Model: "model-a", Input: 7, CacheRead: 5, Output: 3},
			{Source: "subscription", Model: "model-b", Input: 4, Output: 2},
			{Source: "proxy", Model: "model-c", Input: 10, CostEstimateUSD: 0.25},
		},
	}}

	_, items, _ := e.run(t, replay.Config{Name: "mixed"})
	require.Len(t, items, 1)
	assert.Equal(t, int64(31), items[0].Tokens)
	assert.Equal(t, 1, items[0].CostMissingSessions)
	assert.InDelta(t, 0.25, items[0].CostEstimateUSD, 1e-9)
}

func TestReplayQuestionCountsAsAsked(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.runner.works = []engine.WorkResult{{Outcome: engine.OutcomeBlocked, Questions: []string{"which?"}, Turns: 2}}

	_, items, _ := e.run(t, replay.Config{Name: "x"})

	assert.Equal(t, 1, items[0].Asked)
	assert.Equal(t, 1, items[0].Unanswered)
	assert.Equal(t, "question", items[0].Stop)
	assert.Empty(t, items[0].Verify)
	assert.Empty(t, items[0].DiffPath)
}

func TestReplayAnswersReadinessQuestions(t *testing.T) {
	t.Parallel()

	questions := []string{"Which port?", "Is IPv6 needed?"}

	t.Run("every question with a suggested answer", func(t *testing.T) {
		t.Parallel()

		e := newEnv(t)
		e.task(t, "one", true, "aaa")
		e.runner.works = []engine.WorkResult{{Outcome: engine.OutcomeBlocked, Questions: questions, SuggestedAnswers: []string{"8080", "No"}}}

		_, items, _ := e.run(t, replay.Config{Name: "x", Readiness: new(true)})

		var answers []engine.HumanAnsweredPayload

		for _, ev := range e.events(t, e.shadows(t)[0].ID) {
			if ev.Type == engine.HumanAnswered {
				var p engine.HumanAnsweredPayload
				require.NoError(t, json.Unmarshal(ev.Payload, &p))
				answers = append(answers, p)
			}
		}

		require.Len(t, answers, 1, "one answer holds every pair")

		for _, v := range []string{"Which port?", "8080", "Is IPv6 needed?", "No"} {
			assert.Contains(t, answers[0].Text, v)
		}

		assert.Less(t, strings.Index(answers[0].Text, "8080"), strings.Index(answers[0].Text, "Is IPv6 needed?"), "each answer follows its question")
		assert.Equal(t, []string{engine.ModeReadiness, engine.ModeAnswer}, e.runner.modes)
		assert.Equal(t, 2, items[0].Asked)
		assert.Zero(t, items[0].Unanswered)
		assert.Greater(t, items[0].Active, engine.Reduce(e.events(t, items[0].TaskID)).SessionTime)
		assert.Equal(t, engine.ResultPassed, items[0].Verify, "the shadow runs on to verify")
		assert.Empty(t, items[0].Stop)
	})

	t.Run("a question without one", func(t *testing.T) {
		t.Parallel()

		e := newEnv(t)
		e.task(t, "one", true, "aaa")
		e.runner.works = []engine.WorkResult{{Outcome: engine.OutcomeBlocked, Questions: questions, SuggestedAnswers: []string{"8080", ""}}}

		_, items, _ := e.run(t, replay.Config{Name: "x", Readiness: new(true)})

		evs := e.events(t, e.shadows(t)[0].ID)
		assert.False(t, slices.ContainsFunc(evs, func(ev store.Event) bool { return ev.Type == engine.HumanAnswered }))
		assert.Equal(t, engine.StatusCancelled, engine.StatusOf(engine.Reduce(evs)))
		assert.Equal(t, []string{engine.ModeReadiness}, e.runner.modes)
		assert.Equal(t, engine.StopQuestion, items[0].Stop)
		assert.Equal(t, 2, items[0].Asked)
		assert.Equal(t, 2, items[0].Unanswered)
		assert.Empty(t, items[0].Verify)
	})
}

func TestReplayShadowTaskStopsAreRecorded(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	b := e.task(t, "two", true, "bbb")
	e.runner.verifies = []engine.VerifyResult{{Result: engine.ResultFailed, Command: "make test"}}

	_, items, _ := e.run(t, replay.Config{Name: "x", VerifyFix: new(false)})

	require.Len(t, items, 2)
	assert.Equal(t, "verify_failed", items[0].Stop)
	assert.Equal(t, engine.ResultFailed, items[0].Verify)
	assert.Equal(t, b.ID, items[1].SourceTaskID)
	assert.Empty(t, items[1].Stop)
}

func TestReplayEndsTheRunOfAStoppedShadow(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.task(t, "two", true, "bbb")
	e.runner.verifies = []engine.VerifyResult{{Result: engine.ResultFailed, Command: "make test"}}

	_, items, _ := e.run(t, replay.Config{Name: "x", VerifyFix: new(false)})

	require.Len(t, items, 2)
	assert.Equal(t, engine.StopVerifyFailed, items[0].Stop, "the item keeps the stop the shadow ended on")

	var runs []int64

	for i, want := range []engine.Status{engine.StatusCancelled, engine.StatusInReview} {
		evs, err := e.store.Events(t.Context(), e.shadows(t)[i].ID, 0, 0)
		require.NoError(t, err)

		facts := engine.Reduce(evs)
		assert.Equal(t, want, engine.StatusOf(facts))
		assert.False(t, facts.RunOpen)

		for _, ev := range evs {
			if ev.Type == engine.RunStarted {
				runs = append(runs, ev.RunID)
			}
		}
	}

	require.Len(t, runs, 2)
	assert.Equal(t, []release{
		{runs[0], engine.KeepVolumes}, {runs[0], engine.RemoveRun}, {runs[0], engine.RemoveAll}, {runs[1], engine.RemoveRun}, {runs[1], engine.RemoveAll},
	}, e.runner.releases, "the stopped shadow's run ends once it is recorded, and each shadow's home goes once it can run no more")
}

func TestReplayExcludedFromTaskList(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	a := e.task(t, "one", true, "aaa")
	b := e.task(t, "two", false, "bbb")

	e.run(t, replay.Config{Name: "x"})

	got, err := e.store.Tasks(t.Context(), false)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, []int64{a.ID, b.ID}, []int64{got[0].ID, got[1].ID})
	assert.Len(t, e.shadows(t), 1)
}

func TestComparisonAfterRestoringReference(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	ctx := t.Context()
	src := e.task(t, "one", true, "aaa")
	first, _, _ := e.run(t, replay.Config{Name: "first"})
	require.NoError(t, e.loop.Cancel(ctx, src.ID))
	require.NoError(t, e.loop.Restore(ctx, src.ID))
	src.Body = "A different assignment."
	require.NoError(t, engine.EditTask(ctx, e.store, src.ID, store.TaskEdit{Body: &src.Body}))

	second, revised, _ := e.run(t, replay.Config{Name: "second"})
	original, err := e.store.ReplayItems(ctx, first.ID)
	require.NoError(t, err)
	assert.Nil(t, replay.Compare(revised, original)[0].Before)

	_, err = engine.AddImage(ctx, e.store, store.Image{TaskID: src.ID, Name: "screen.png", Type: "image/png"}, strings.NewReader("screen"))
	require.NoError(t, err)
	_, withImage, _ := e.run(t, replay.Config{Name: "third"})
	beforeImage, err := e.store.ReplayItems(ctx, second.ID)
	require.NoError(t, err)
	assert.Nil(t, replay.Compare(withImage, beforeImage)[0].Before)

	_, same, _ := e.run(t, replay.Config{Name: "fourth"})
	assert.NotNil(t, replay.Compare(same, withImage)[0].Before)

	shadow := withImage[0].TaskID
	require.NoError(t, e.loop.Cancel(ctx, shadow))
	require.ErrorIs(t, e.loop.Restore(ctx, shadow), engine.ErrRefused)
}

func TestReplayCarriesImages(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	src := e.task(t, "one", true, "aaa")

	for _, name := range []string{"first.png", "second.png"} {
		_, err := engine.AddImage(t.Context(), e.store, store.Image{TaskID: src.ID, Name: name, Type: "image/png"}, strings.NewReader(name))
		require.NoError(t, err)
	}

	var atWork []store.Image

	e.runner.duringWork = func(int) {
		var err error

		atWork, err = e.store.TaskImages(t.Context(), e.shadows(t)[0].ID)
		require.NoError(t, err)
	}

	e.run(t, replay.Config{Name: "x"})

	shadows := e.shadows(t)
	require.Len(t, shadows, 1)

	images := func(id int64) []engine.Image {
		v, err := e.loop.View(t.Context(), id, nil)
		require.NoError(t, err)

		return v.Images
	}

	want, got := images(src.ID), images(shadows[0].ID)
	require.Len(t, got, 2)

	for i := range got {
		assert.NotEqual(t, want[i].ID, got[i].ID, "rows of the shadow's own")
		got[i].ID = want[i].ID
	}

	assert.Equal(t, want, got, "the source's images, in their order")
	assert.Len(t, atWork, 2, "the shadow has them while its agent works")
}

func TestReplayDoesNotTouchSourceTask(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	src := e.task(t, "one", true, "aaa")

	_, err := e.store.Append(t.Context(), src.ID, -1, []store.Event{{Type: engine.TaskStarted, Actor: "user"}}, nil)
	require.NoError(t, err)

	before, err := e.store.Events(t.Context(), src.ID, 0, 0)
	require.NoError(t, err)

	src, err = e.store.Task(t.Context(), src.ID)
	require.NoError(t, err)

	e.run(t, replay.Config{Name: "x", Model: "model-b"})

	after, err := e.store.Events(t.Context(), src.ID, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	got, err := e.store.Task(t.Context(), src.ID)
	require.NoError(t, err)
	assert.Equal(t, src, got)
}

func TestReplayLeavesOutMarkedTasksOfARemovedProject(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	live := e.task(t, "live", true, "aaa")

	gone, err := e.store.CreateProject(t.Context(), store.Project{
		Name: "old", RepoURL: "https://example.com/old.git", BaseBranch: "main",
		Baseline: &store.Baseline{Commit: "tip", Passed: true},
	})
	require.NoError(t, err)

	orphan, err := e.store.CreateTask(t.Context(), store.Task{ProjectID: gone.ID, Title: "orphan", BaseCommit: "bbb", Reference: true})
	require.NoError(t, err)
	require.NoError(t, e.loop.Cancel(t.Context(), orphan.ID))
	require.NoError(t, e.loop.RemoveProject(t.Context(), gone.ID))

	_, items, _ := e.run(t, replay.Config{Name: "baseline"})
	require.Len(t, items, 1)
	assert.Equal(t, live.ID, items[0].SourceTaskID)

	t.Run("none of a live project", func(t *testing.T) {
		task, err := e.store.Task(t.Context(), live.ID)
		require.NoError(t, err)

		task.Reference = false
		require.NoError(t, e.store.UpdateTask(t.Context(), task))

		_, err = replay.Run(t.Context(), e.store, e.loop, replay.Config{Name: "x"}, e.drive, &bytes.Buffer{})
		require.ErrorIs(t, err, replay.ErrNoReferenceTasks)
	})
}

func TestReplayEmptySet(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "plain", false, "aaa")
	e.task(t, "never prepared", true, "")

	var out bytes.Buffer

	_, err := replay.Run(t.Context(), e.store, e.loop, replay.Config{Name: "x"}, e.drive, &out)
	require.ErrorIs(t, err, replay.ErrNoReferenceTasks)

	_, ok, err := e.store.PreviousReplay(t.Context(), 1<<40)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, e.shadows(t))
}

// failingStore makes reading one task's events fail, which RunTask returns as an error.
type failingStore struct {
	*store.Store

	taskID int64
}

func (f failingStore) Events(ctx context.Context, taskID, afterID int64, limit int) ([]store.Event, error) {
	if taskID == f.taskID {
		return nil, errors.New("disk gone")
	}

	return f.Store.Events(ctx, taskID, afterID, limit)
}

func TestReplayRunErrorEndsTheReplay(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	first := e.task(t, "one", true, "aaa")
	e.task(t, "two", true, "bbb")
	e.task(t, "three", true, "ccc")

	// Shadow ids follow the three sources in order.
	e.loop.Store = failingStore{Store: e.store, taskID: 5}

	var out bytes.Buffer

	r, err := replay.Run(t.Context(), e.store, e.loop, replay.Config{Name: "x"}, e.drive, &out)
	require.Error(t, err)
	assert.NotZero(t, r.ID)

	items, err := e.store.ReplayItems(t.Context(), r.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, first.ID, items[0].SourceTaskID)
	assert.Len(t, e.shadows(t), 2, "the failed shadow stays, the third source never starts")
	assert.Equal(t, 1, strings.Count(out.String(), "\n"))
	assert.Nil(t, r.EndedAt)

	_, ok, err := e.store.PreviousReplay(t.Context(), r.ID+1)
	require.NoError(t, err)
	assert.False(t, ok, "a cut-off replay is not a comparison base")
}

// events reads the task's events.
func (e *env) events(t *testing.T, taskID int64) []store.Event {
	t.Helper()

	evs, err := e.store.Events(t.Context(), taskID, 0, 0)
	require.NoError(t, err)

	return evs
}

func TestReplayDrivesItsShadows(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.task(t, "two", true, "bbb")
	e.runner.verifies = []engine.VerifyResult{{Result: engine.ResultFailed, Command: "make test"}}

	var driven []int64

	r, err := replay.Run(t.Context(), e.store, e.loop, replay.Config{Name: "x", VerifyFix: new(false)},
		func(ctx context.Context, id int64) (engine.Status, error) {
			driven = append(driven, id)

			return e.drive(ctx, id)
		}, io.Discard)
	require.NoError(t, err)
	require.NotNil(t, r.EndedAt)

	shadows := e.shadows(t)
	require.Len(t, shadows, 2)
	assert.Equal(t, []int64{shadows[0].ID, shadows[0].ID, shadows[1].ID}, driven,
		"each shadow is driven once it is started, and a stopped one again once it is cancelled")

	for _, sh := range shadows {
		assert.Equal(t, engine.TaskStarted, e.events(t, sh.ID)[0].Type, "a shadow starts as any task does")
	}
}

func TestInterruptedReplayCancelsItsShadows(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.task(t, "two", true, "bbb")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	e.runner.duringWork = func(n int) {
		if n == 2 {
			cancel()
		}
	}

	r, err := replay.Run(ctx, e.store, e.loop, replay.Config{Name: "x"}, e.drive, io.Discard)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, r.EndedAt)

	_, ok, err := e.store.PreviousReplay(t.Context(), r.ID+1)
	require.NoError(t, err)
	assert.False(t, ok, "an interrupted replay is not a comparison base")

	shadows := e.shadows(t)
	require.Len(t, shadows, 2)

	for i, want := range []engine.Status{engine.StatusInReview, engine.StatusCancelled} {
		evs := e.events(t, shadows[i].ID)
		assert.Equal(t, want, engine.StatusOf(engine.Reduce(evs)))
		assert.Equal(t, i == 1, slices.ContainsFunc(evs, func(ev store.Event) bool { return ev.Type == engine.HumanCancelled }),
			"only the shadow the interrupt cut is cancelled")
	}
}

func TestReplayRefusedWithoutBaseline(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")

	e.project.Baseline = nil
	require.NoError(t, e.store.UpdateProject(t.Context(), e.project))

	r, err := replay.Run(t.Context(), e.store, e.loop, replay.Config{Name: "x"}, e.drive, io.Discard)
	require.ErrorIs(t, err, engine.ErrNoBaseline)
	assert.Nil(t, r.EndedAt)
	assert.Empty(t, e.runner.configs, "no run starts")

	for _, sh := range e.shadows(t) {
		assert.Empty(t, e.events(t, sh.ID))
	}
}

func TestShadowCancelledFromOutsideEndsTheReplay(t *testing.T) {
	t.Parallel()

	e := newEnv(t)
	e.task(t, "one", true, "aaa")
	e.task(t, "two", true, "bbb")

	// As a person, or another replay, cancels the shadow while it is driven.
	drive := func(ctx context.Context, id int64) (engine.Status, error) {
		require.NoError(t, e.loop.Cancel(ctx, id))

		return e.drive(ctx, id)
	}

	r, err := replay.Run(t.Context(), e.store, e.loop, replay.Config{Name: "x"}, drive, io.Discard)
	require.Error(t, err)
	require.NotErrorIs(t, err, engine.ErrRefused, "the replay cancels nothing itself")
	assert.Nil(t, r.EndedAt)

	_, ok, err := e.store.PreviousReplay(t.Context(), r.ID+1)
	require.NoError(t, err)
	assert.False(t, ok, "a replay with a shadow cancelled from outside is not a comparison base")

	items, err := e.store.ReplayItems(t.Context(), r.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Len(t, e.shadows(t), 1, "the second source never starts")
}

// A task of a batch ran from its batch's commits, which a replay of it alone
// would not have, so it is not marked.
func TestMarkRefusesAMember(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	member, plain := e.draft(t), e.draft(t)

	_, err := e.loop.CreateBatch(ctx, e.project.ID, "Tab bar", []int64{member}, false)
	require.NoError(t, err)

	require.ErrorIs(t, replay.Mark(ctx, e.store, member, true), engine.ErrRefused)
	assert.False(t, e.stored(t, member).Reference)
	require.NoError(t, replay.Mark(ctx, e.store, member, false), "a mark is always cleared")

	require.NoError(t, replay.Mark(ctx, e.store, plain, true))
	assert.True(t, e.stored(t, plain).Reference)
	require.NoError(t, replay.Mark(ctx, e.store, plain, false))
	assert.False(t, e.stored(t, plain).Reference)
}

func (e *env) draft(t *testing.T) int64 {
	t.Helper()

	d, err := e.store.CreateTask(t.Context(), store.Task{ProjectID: e.project.ID, Title: "Draft"})
	require.NoError(t, err)

	return d.ID
}

func (e *env) stored(t *testing.T, id int64) store.Task {
	t.Helper()

	got, err := e.store.Task(t.Context(), id)
	require.NoError(t, err)

	return got
}

func TestClaudeReplayRestoresDormantKeyMode(t *testing.T) {
	ctx := t.Context()
	e := newEnv(t)
	e.task(t, "one", true, "aaa")

	for k, v := range map[string]string{"endpoint_mode": "key", "endpoint_url": "https://gateway.example", "endpoint_auth_header": "bearer", "task_budget_usd": "5", "model_prices": `{"*":{"input":1,"output":1,"cache_read":1,"cache_write":1}}`} {
		require.NoError(t, e.store.SetSetting(ctx, k, v))
	}

	require.NoError(t, e.loop.Vault.Set(ctx, engine.SecretEndpointCredential, "claude-key-value"))
	require.NoError(t, e.store.UpdateSettings(ctx, store.SettingsUpdate{
		Apply: func(current map[string]string) (map[string]string, error) {
			return engine.ApplySettings(current, map[string]string{"harness": engine.HarnessCodex, "model_work": "beta"})
		},
	}))
	before, err := e.store.Settings(ctx)
	require.NoError(t, err)

	var work engine.RunConfig

	e.runner.beforeWork = func(c engine.RunConfig) { work = c }
	e.run(t, replay.Config{Name: "back", Harness: engine.HarnessClaudeCode, Model: "model-a", Review: new(false)})
	require.Len(t, e.runner.configs, 1)
	prepare := e.runner.configs[0]
	assert.True(t, prepare.WithoutModel)
	assert.Empty(t, prepare.Endpoint.Credential)
	assert.Equal(t, engine.HarnessClaudeCode, work.Harness)
	assert.Equal(t, "key", work.Endpoint.Mode)
	assert.Equal(t, "claude-key-value", work.Endpoint.Credential)
	assert.True(t, work.Budget.Capped)

	after, err := e.store.Settings(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
