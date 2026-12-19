//go:build integration

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/store"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

func TestCodexCredentialIsolationAndReconnect(t *testing.T) {
	const (
		first  = "access-canary-before"
		next   = "access-canary-after"
		done   = `{"status":"done","title":"Extend notes","summary":"Added change-marker","questions":[],"where_to_look":[],"assumptions":[]}`
		review = `{"asked":{"pass":true,"reason":"met"},"built":{"pass":true,"reason":"tested"},"findings":[]}`
	)

	ctx := t.Context()
	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{Credential: first, Command: "echo change-marker >> notes.txt"},
		mockresponses.Step{Credential: first, Text: done},
		mockresponses.Step{Credential: first, Status: http.StatusUnauthorized, ErrorCode: "token_revoked"},
		mockresponses.Step{Credential: next, Text: review})
	ca, _, _ := sandboxtest.CA(t)
	image := sandboxtest.ResponsesImageWithCA(t, rt, claudecode.Version, claudecode.SHA512, api.Host, ca)
	px := openPublishFixture(t, engine.ForgeAccess{Token: publishToken}, image)
	loop := codexPipeline(t, px)
	require.NoError(t, loop.Vault.Set(ctx, engine.SecretEndpointCredential, plantedEndpoint))
	require.NoError(t, loop.Vault.Set(ctx, engine.ProjectSecretName("notes", "SETUP_ONLY"), plantedSetup))

	id := codex.Registration{ClientID: "client-canary", Subject: "subject-canary", Email: "owner-canary@example.test"}
	secrets := credentialCanaries{
		"initial access": first, "replacement access": next, "refresh": "refresh-canary", "identity": "identity-canary",
		"client": id.ClientID, "subject": id.Subject, "email": id.Email, "Claude": plantedEndpoint,
		"setup": plantedSetup, "forge": publishToken, "HTTP error body": "private-marker",
	}
	accounts := codex.NewAccounts(loop.Vault, func(_ context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		assert.Equal(t, codex.ExchangeCode, req.Operation)

		return codex.AccountReply{Registration: id, Tokens: codex.Tokens{
			Access: req.Exchange.Code, Refresh: secrets["refresh"], ID: secrets["identity"],
			Scope: "chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(time.Hour),
		}}, nil
	})
	t.Cleanup(accounts.Shutdown)

	connect := func(access string) string {
		t.Helper()

		candidate, err := accounts.Enroll(ctx, codex.Exchange{ClientID: id.ClientID, Code: access}, false)
		require.NoError(t, err)
		require.NoError(t, accounts.Activate(ctx, candidate))

		return candidate.Registration.Reference
	}
	ref := connect(first)
	loop.CodexConnection = accounts.Connection
	px.r.OpenInference = func(ctx context.Context, _ string, claim engine.InferenceClaim) (proxy.Authorize, error) {
		grant, err := accounts.Grant(ctx, claim.Connection)
		if err != nil {
			return nil, err
		}

		return func(ctx context.Context, sequence int) proxy.Authorization {
			reply, err := grant(ctx, func() error { return loop.ReserveInference(ctx, claim, sequence) })
			if !assert.NoError(t, err) {
				return proxy.Authorization{Failure: proxy.Revoked}
			}

			// Inspect after a tool round, then again with the retained home after reconnect.
			if sequence == 2 || reply.Token == next {
				secrets.inspectTask(ctx, t, px, claim.RunID)
			}

			return reply
		}, nil
	}

	project, err := engine.AddProject(ctx, loop.Store, store.Project{
		Name: "notes", RepoURL: px.c.Repo.URL, BaseBranch: "main", Switches: map[string]bool{"readiness": false},
		SetupCommand: `test -n "$SETUP_ONLY"`, SecretVars: []string{"SETUP_ONLY"},
		VerifyCommand: `test -z "$SETUP_ONLY" && grep -Fxq 'first line' notes.txt && git rev-parse HEAD`,
	})
	require.NoError(t, err)
	baseline, _, err := loop.CheckProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, baseline.Baseline)

	task, err := loop.AddTask(ctx, store.Task{ProjectID: project.ID, Title: "Append change-marker to notes.txt"}, nil, true)
	require.NoError(t, err)
	status, err := loop.RunTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)

	account, err := accounts.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, codex.Reconnect, account.State)
	require.Empty(t, px.fake.Pulls())
	require.Len(t, api.Requests(), 3)

	require.Equal(t, ref, connect(next))
	require.NoError(t, loop.Retry(ctx, task.ID))
	status, err = loop.RunTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)

	events, err := loop.Store.Events(ctx, task.ID, 0, 0)
	require.NoError(t, err)
	usage, err := loop.Store.UsageTotals(ctx, task.ID)
	require.NoError(t, err)
	require.NotEmpty(t, usage)
	checks := pipelineEvents[engine.VerifyEndedPayload](t, events, engine.VerifyEnded)
	require.Len(t, checks, 1)
	require.Equal(t, engine.ResultPassed, checks[0].Result)
	reviews := pipelineEvents[engine.ReviewEndedPayload](t, events, engine.ReviewEnded)
	require.Len(t, reviews, 2)
	require.Equal(t, engine.OutcomeRestricted, reviews[0].Outcome)
	require.Contains(t, reviews[0].Detail, "req_fixture")
	require.Equal(t, engine.ReviewReviewed, reviews[1].Outcome)

	pr := engine.Reduce(events).PR
	require.NotNil(t, pr)
	require.Equal(t, lastCommit(checks[0].Output), pr.Head)
	require.Len(t, px.fake.Pulls(), 1)
	require.Contains(t, px.fake.Pulls()[0].Body, "change-marker")

	requests := api.Requests()
	require.Len(t, requests, 4)

	for _, r := range requests {
		require.True(t, r.Admitted)
	}

	require.NotEmpty(t, px.seen())

	for _, token := range px.seen() {
		if token != publishToken {
			t.Error("unexpected git credential")
		}
	}

	forge := px.fake.Requests()
	require.NotEmpty(t, forge)

	for i, r := range forge {
		if r.Header.Get("Authorization") != "Bearer "+publishToken {
			t.Error("unexpected forge credential")
		}

		forge[i].Header = r.Header.Clone()
		forge[i].Header.Del("Authorization")
	}

	for name, data := range map[string]any{"model requests": requests, "events": events, "usage": usage, "pull request": px.fake.Pulls(), "forge": forge} {
		raw, err := json.Marshal(data)
		require.NoError(t, err)
		secrets.check(t, name, raw)
	}

	for _, path := range []string{pr.Export.DiffPath, pr.Export.BundlePath} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotEmpty(t, data)
		secrets.check(t, path, data)
	}
}

type credentialCanaries map[string]string

func (secrets credentialCanaries) inspectTask(ctx context.Context, t *testing.T, px *publishFixture, runID int64) {
	t.Helper()

	rt := px.r.rt

	containers, _, err := rt.List(ctx, "cavu.instance="+px.c.InstanceID)
	if err != nil || len(containers) != 2 {
		t.Errorf("expected phase and sidecar containers, got %d (%v)", len(containers), err)

		return
	}

	read := func(args ...string) []byte {
		data, err := exec.CommandContext(ctx, rt.Bin, args...).CombinedOutput()
		if err != nil {
			t.Errorf("runtime %s failed: %v", args[0], err)
		}

		secrets.check(t, args[0], data)

		return data
	}

	for _, name := range containers {
		inspect := read("container", "inspect", name)
		assert.True(t, bytes.Contains(inspect, []byte(px.c.InstanceID)))
		read("logs", name)

		if strings.Contains(name, "-sidecar-") {
			continue
		}

		procs := read("exec", name, "sh", "-ec", `for f in /proc/[0-9]*/cmdline /proc/[0-9]*/environ; do cat "$f" || test ! -e "$f"; done`)
		standIn := px.r.state(runID).standIn
		assert.NotEmpty(t, standIn)
		assert.True(t, bytes.Contains(procs, []byte(standIn)))

		files := read("exec", name, "sh", "-ec", `find /home/agent -type f -exec cat {} +`)
		assert.True(t, bytes.Contains(files, []byte("change-marker")))
		read("exec", name, "sh", "-ec", `find /workspace /cache /handoff /tmp /run/cavu -type f -exec cat {} +`)
	}
}

func (secrets credentialCanaries) check(t *testing.T, where string, data []byte) {
	t.Helper()

	for kind, secret := range secrets {
		if bytes.Contains(data, []byte(secret)) {
			t.Errorf("%s contains %s canary", where, kind)
		}
	}
}
