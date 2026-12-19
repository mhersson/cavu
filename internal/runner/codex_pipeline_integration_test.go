//go:build integration

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/store"
	"github.com/mhersson/cavu/internal/testkit/gitrepo"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

func TestCodexPipelineToForge(t *testing.T) {
	const done = `{"status":"done","title":"Extend the notes","summary":"Updated notes","questions":[],"where_to_look":[],"assumptions":[]}`

	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{Text: `{"status":"ready","questions":[]}`},
		mockresponses.Step{Command: "echo broken > notes.txt"},
		mockresponses.Step{Text: done},
		mockresponses.Step{Command: `printf 'first line\nsecond line\n' > notes.txt`},
		mockresponses.Step{Text: done},
		mockresponses.Step{Command: `grep -Fxq '+second line' /run/cavu/review.patch && ! (echo overwritten > notes.txt) && printf 'readonly-%s' "$(git rev-parse HEAD)"`},
		mockresponses.Step{Text: `{"asked":{"pass":false,"reason":"incomplete"},"built":{"pass":true,"reason":"checked"},"findings":[{"severity":"important","where":"","what":"missing-third-line","why":"incomplete"}]}`},
		mockresponses.Step{Command: "echo 'third line' >> notes.txt"},
		mockresponses.Step{Text: done},
		mockresponses.Step{Command: `grep -Fxq '+third line' /run/cavu/fix.patch && ! grep -Fxq '+second line' /run/cavu/fix.patch && printf 'scoped-%s' "$(git rev-parse HEAD)"`},
		mockresponses.Step{Text: `{"verdicts":[{"finding":1,"addressed":true,"evidence":"third line added"}],"breakage":[]}`},
		mockresponses.Step{Command: "echo replacement > notes.txt"},
		mockresponses.Step{Text: done},
		mockresponses.Step{Text: "{}"})
	ca, _, _ := sandboxtest.CA(t)
	image := sandboxtest.ResponsesImageWithCA(t, rt, claudecode.Version, claudecode.SHA512, api.Host, ca)
	px := openPublishFixture(t, engine.ForgeAccess{Token: publishToken}, image)
	loop := codexPipeline(t, px)
	ctx := t.Context()

	project, err := engine.AddProject(ctx, loop.Store, store.Project{
		Name: "notes", RepoURL: px.c.Repo.URL, BaseBranch: "main",
		VerifyCommand: `git rev-parse HEAD && grep -Fxq 'first line' notes.txt`,
	})
	require.NoError(t, err)
	base, _, err := loop.CheckProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, base.Baseline, base.Output)

	events, f := runCodexTask(t, loop, project.ID, "Extend notes to three lines")
	starts := pipelineEvents[engine.SessionStartedPayload](t, events, engine.SessionStarted)
	modes := []string{engine.ModeReadiness, engine.ModeStart, engine.ModeFixVerify, engine.ModeFixReview}
	require.Len(t, starts, len(modes))

	for i, start := range starts {
		assert.Equal(t, modes[i], start.Mode)
		assert.Equal(t, i > 0, start.Resume)
		assert.Equal(t, starts[0].SessionID, start.SessionID)
	}

	threads := pipelineEvents[engine.ThreadBoundPayload](t, events, engine.ThreadBound)
	require.Len(t, threads, 3)
	assert.NotEqual(t, threads[0].ThreadID, threads[1].ThreadID)
	assert.NotEqual(t, threads[0].ThreadID, threads[2].ThreadID)
	assert.NotEqual(t, threads[1].ThreadID, threads[2].ThreadID)

	sessions := pipelineEvents[engine.SessionEndedPayload](t, events, engine.SessionEnded)
	checks := pipelineEvents[engine.VerifyEndedPayload](t, events, engine.VerifyEnded)
	require.Len(t, sessions, 4)
	require.Len(t, checks, 3)

	for i, result := range []string{engine.ResultFailed, engine.ResultPassed, engine.ResultPassed} {
		require.Equal(t, result, checks[i].Result, checks[i].Output)
		require.Equal(t, engine.OutcomeDone, sessions[i+1].Outcome)
		require.NotEmpty(t, sessions[i+1].HeadCommit)
		assert.Equal(t, sessions[i+1].HeadCommit, lastCommit(checks[i].Output))
	}

	reviews := pipelineEvents[engine.ReviewEndedPayload](t, events, engine.ReviewEnded)
	require.Len(t, reviews, 2)
	assert.False(t, reviews[0].Scoped)
	assert.True(t, reviews[1].Scoped)
	assert.Equal(t, []bool{true}, reviews[1].Addressed)
	assert.Equal(t, sessions[2].HeadCommit, reviews[0].Head)
	assert.Equal(t, sessions[3].HeadCommit, reviews[1].Head)

	requests := api.Requests()
	require.Len(t, requests, 11)
	assert.Equal(t, len(requests), f.Turns)

	for i, marker := range map[int]string{
		3: sessions[1].HeadCommit, 6: "readonly-" + reviews[0].Head,
		7: "missing-third-line", 9: "missing-third-line", 10: "scoped-" + reviews[1].Head,
	} {
		body, err := json.Marshal(requests[i].Body)
		require.NoError(t, err)
		assert.Truef(t, bytes.Contains(body, []byte(marker)), "model request %d lacks %q", i+1, marker)
	}

	pulls := px.fake.Pulls()
	require.Len(t, pulls, 1)
	assert.Equal(t, "main", pulls[0].Base)
	assert.Equal(t, f.PR.Branch, pulls[0].Head)
	assert.True(t, pulls[0].Draft)
	assert.False(t, pulls[0].Merged)
	assert.Equal(t, base.BaseCommit, gitrepo.Git(t, px.bare, "rev-parse", "main"))
	assert.Equal(t, f.PR.Head, gitrepo.Git(t, px.bare, "rev-parse", f.PR.Branch))
	assert.Equal(t, f.PR.Head, f.PR.Export.HeadCommit)
	assert.Equal(t, f.PR.Head, lastCommit(checks[2].Output))
	assert.Equal(t, "first line\nsecond line\nthird line", gitrepo.Git(t, px.bare, "show", f.PR.Head+":notes.txt"))

	// The replacement would fail the original check. A waiver lets it through,
	// and a reviewer without a verdict leaves the decision to the person.
	project.VerifyCommand, project.VerifyWaived = "", true
	project.Switches = map[string]bool{"readiness": false}
	require.NoError(t, engine.EditProject(ctx, loop.Store, project))

	events, waived := runCodexTask(t, loop, project.ID, "Replace the notes")
	checks = pipelineEvents[engine.VerifyEndedPayload](t, events, engine.VerifyEnded)
	require.Len(t, checks, 1)
	assert.Equal(t, engine.ResultWaived, checks[0].Result)
	reviews = pipelineEvents[engine.ReviewEndedPayload](t, events, engine.ReviewEnded)
	require.Len(t, reviews, 1)
	assert.Equal(t, engine.ReviewFailed, reviews[0].Outcome)
	assert.Equal(t, waived.PR.Head, reviews[0].Head)
	assert.Len(t, api.Requests(), len(requests)+3)

	pulls = px.fake.Pulls()
	require.Len(t, pulls, 2)
	assert.False(t, pulls[1].Merged)
	assert.Equal(t, base.BaseCommit, gitrepo.Git(t, px.bare, "rev-parse", "main"))
	assert.Equal(t, waived.PR.Head, gitrepo.Git(t, px.bare, "rev-parse", pulls[1].Head))
	assert.Equal(t, "replacement", gitrepo.Git(t, px.bare, "show", waived.PR.Head+":notes.txt"))
}

func runCodexTask(t *testing.T, loop *engine.Loop, projectID int64, title string) ([]store.Event, engine.Facts) {
	t.Helper()

	ctx := t.Context()
	task, err := loop.AddTask(ctx, store.Task{ProjectID: projectID, Title: title}, nil, true)
	require.NoError(t, err)
	status, err := loop.RunTask(ctx, task.ID)
	require.NoError(t, err)
	events, err := loop.Store.EventsOmitting(ctx, task.ID, engine.ProgressTypes...)
	require.NoError(t, err)

	f := engine.Reduce(events)
	require.Equalf(t, engine.StatusInReview, status, "stop: %+v", f.OpenStop)
	require.NotNil(t, f.PR)

	return events, f
}

func codexPipeline(t *testing.T, px *publishFixture) *engine.Loop {
	t.Helper()

	loop, _ := pipelineLoop(t, px, "dummy")
	require.NoError(t, loop.ChangeSettings(t.Context(), map[string]string{
		"harness": engine.HarnessCodex, "endpoint_mode": "subscription", "model_work": "gpt-6.2-sol",
	}, nil, nil))

	return loop
}

func pipelineLoop(t *testing.T, px *publishFixture, codexCredential string) (*engine.Loop, *store.Store) {
	t.Helper()

	ctx := t.Context()
	dir := t.TempDir()
	s, err := store.Open(ctx, filepath.Join(dir, "cavu.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Close()) })

	vault, err := auth.NewVault(s, make([]byte, auth.MasterKeyLen))
	require.NoError(t, err)
	require.NoError(t, vault.Set(ctx, engine.SecretForgeToken, px.c.Repo.Access.Token))

	for k, v := range map[string]string{
		"instance_id": px.c.InstanceID, "commit_name": px.c.Identity.Name, "commit_email": px.c.Identity.Email,
	} {
		require.NoError(t, s.SetSetting(ctx, k, v))
	}

	loop := &engine.Loop{
		Runner: px.r, Store: s, Vault: vault, Now: time.Now, DataDir: dir, Image: px.c.Image,
		CodexConnection: func(context.Context) (string, error) { return "test-account", nil },
	}
	px.r.drivers.Codex = codex.New("test")
	px.r.BindThread = loop.BindThread
	px.r.OpenInference = func(_ context.Context, _ string, claim engine.InferenceClaim) (proxy.Authorize, error) {
		return func(ctx context.Context, sequence int) proxy.Authorization {
			if !assert.NoError(t, loop.ReserveInference(ctx, claim, sequence)) {
				return proxy.Authorization{Failure: proxy.Revoked}
			}

			return proxy.Authorization{Token: codexCredential}
		}, nil
	}

	return loop, s
}

func pipelineEvents[T any](t *testing.T, events []store.Event, typ string) []T {
	t.Helper()

	var payloads []T

	for _, e := range events {
		if e.Type == typ {
			var p T
			require.NoError(t, json.Unmarshal(e.Payload, &p))
			payloads = append(payloads, p)
		}
	}

	return payloads
}
