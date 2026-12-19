package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type authRuntime struct {
	*fakeRuntime
	helper codex.AccountCall
}

func (r authRuntime) accountCall(_, _ string) codex.AccountCall {
	return r.helper
}

func TestCodexCLI(t *testing.T) {
	dir := t.TempDir()
	rt := authRuntime{fakeRuntime: &fakeRuntime{labels: sandbox.ImageLabels{CavuVersion: version, AgentVersion: claudecode.Version, CodexVersion: codex.Version}, found: true}}

	var revoked string

	rt.helper = func(_ context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		var reply codex.AccountReply

		switch req.Operation {
		case codex.ExchangeCode:
			reply.Registration = codex.Registration{ClientID: req.Exchange.ClientID, Subject: req.Exchange.ClientID + "sub", Email: req.Exchange.ClientID + "@example.org"}
			reply.Tokens = codex.Tokens{Access: "private-access", Refresh: "private-refresh-" + req.Exchange.ClientID, ID: "private-identity", Scope: "chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(time.Hour)}
		case codex.Revoke:
			revoked = req.Tokens.Refresh
		case codex.ListModels:
			reply.Models = []codex.Model{{ID: "my-model"}}
		default:
			return reply, codex.ErrUnavailable
		}

		return reply, nil
	}

	previous := detectRuntime
	detectRuntime = func(context.Context, string, *forge.Client) (containerRuntime, error) { return rt, nil }

	t.Cleanup(func() { detectRuntime = previous })

	account := func(args ...string) string {
		t.Helper()

		var out bytes.Buffer
		require.NoError(t, runCodex(t.Context(), append(args, "--data-dir", dir), nil, &out, io.Discard))
		assert.NotContains(t, out.String(), "private-")

		return out.String()
	}
	assert.Equal(t, codex.Disconnected, strings.TrimSpace(account("status")))
	require.ErrorIs(t, runCodex(t.Context(), []string{"status", "--models", "--data-dir", dir}, nil, io.Discard, io.Discard), codex.ErrReconnect)

	sign := func(id, answer string, fresh bool) error {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		reader, writer := io.Pipe()
		defer reader.Close()

		done := make(chan error, 1)

		args := []string{"login", "--data-dir", dir}
		if fresh {
			args = append(args, "--new-account")
		}

		go func() {
			defer writer.Close()

			done <- runCodex(ctx, args, strings.NewReader(answer), writer, io.Discard)
		}()

		scan := bufio.NewScanner(reader)
		require.True(t, scan.Scan())
		require.True(t, scan.Scan())
		u, err := url.Parse(scan.Text())
		require.NoError(t, err)

		q := u.Query()

		params := url.Values{"code": {"test-code"}, "state": {q.Get("state")}}
		if q.Has("agent_name_hint") {
			params.Set("client_id", id)
		} else {
			assert.Equal(t, id, q.Get("client_id"))
		}

		req, err := http.NewRequestWithContext(ctx, "GET", q.Get("redirect_uri")+"?"+params.Encode(), nil)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, 200, res.StatusCode)

		for scan.Scan() {
			assert.NotContains(t, scan.Text(), "private-")
		}

		return <-done
	}

	require.NoError(t, sign("issued", "", false))
	assert.Contains(t, account("status", "--models"), "my-model")
	cavuIn(t, dir, "settings", "set", "harness", "codex", "model_work", "my-model", "commit_name", "Example", "commit_email", "me@example.org")
	settings := storedSettings(t, dir)
	assert.Equal(t, "codex", settings["harness"])
	assert.Equal(t, "subscription", settings["endpoint_mode"])
	assert.Equal(t, "my-model", settings["model_work"])

	rt.runner = &fakeRunner{work: engine.WorkResult{Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head456"}}

	cavuIn(t, dir, "project", "add", "web", "--repo", repo, "--verify", "make test")
	cavuIn(t, dir, "project", "set", "web", "--switch", "readiness=off", "--switch", "publish=off")
	storeBaseline(t, dir, "web")
	cavuIn(t, dir, "settings", "set", "effort_work", "medium", "model_review", "review-model")

	task := addTask(t, dir, "Check the login")
	cavuIn(t, dir, "task", "run", task)
	require.Contains(t, rt.runner.actions, engine.KindVerify)
	cavuIn(t, dir, "settings", "set", "model_work", "other-model")

	shown := cavuIn(t, dir, "task", "show", task)
	for _, value := range []string{"my-model", "review-model", "medium", "codex"} {
		assert.Contains(t, shown, value)
	}

	for _, value := range []string{"issued@example.org", "private-", "other-model"} {
		assert.NotContains(t, shown, value)
	}

	cavuIn(t, dir, "task", "mark", task)

	for _, extra := range [][]string{nil, {"--harness", "codex"}} {
		code, _, _ := runCavu(append([]string{"replay", "--name", "untrusted", "--data-dir", dir, "--image", "custom"}, extra...)...)
		require.NotZero(t, code)
	}

	replays, _ := storedReplays(t, dir)
	assert.Empty(t, replays)

	rt.found = false

	var refused bytes.Buffer

	err := runCodex(t.Context(), []string{"status", "--models", "--data-dir", dir}, nil, &refused, io.Discard)
	require.Error(t, err)
	require.NotErrorIs(t, err, codex.ErrNotSent)
	require.Empty(t, refused.String())

	rt.found = true

	require.Error(t, sign("another", "no\n", true))
	assert.Equal(t, "private-refresh-another", revoked)
	assert.Contains(t, account("status"), "issued@example.org")
	require.NoError(t, sign("another", "switch\n", true))
	assert.Equal(t, "private-refresh-issued", revoked)
	assert.Contains(t, account("status"), "another@example.org")
	assert.Equal(t, codex.Disconnected, strings.TrimSpace(account("logout")))
	assert.Equal(t, "private-refresh-another", revoked)
	require.NoError(t, sign("another", "", false))

	a, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	defer a.close()

	require.NoError(t, a.lock(roleServe))
	assert.Contains(t, account("status"), "another@example.org")

	for _, args := range [][]string{{"login"}, {"logout"}, {"status", "--models"}} {
		require.Error(t, runCodex(t.Context(), append(args, "--data-dir", dir), nil, io.Discard, io.Discard))
	}
}

func TestAccountHelperRequiresLockAndCheckedImage(t *testing.T) {
	a, err := openApp(t.Context(), t.TempDir())
	require.NoError(t, err)

	defer a.close()

	rt := &fakeRuntime{}
	useFakeRuntime(t, rt)

	a.image = "another-image"
	_, err = a.checkedAccountCall(t.Context())
	require.Error(t, err)
	require.Empty(t, rt.image)
	require.NoError(t, a.lock(roleVerb))
	_, err = a.checkedAccountCall(t.Context())
	require.Error(t, err)
	require.Equal(t, sandbox.ImageName(version), rt.image)
}

func TestLoginPortAndCancellation(t *testing.T) {
	dir := t.TempDir()
	for _, port := range []string{"-1", "65536"} {
		err := runCodex(t.Context(), []string{"login", "--port", port, "--data-dir", dir}, nil, io.Discard, io.Discard)

		var usage exitError
		require.ErrorAs(t, err, &usage)
		require.Equal(t, 2, usage.code)
	}

	rt := authRuntime{fakeRuntime: &fakeRuntime{labels: sandbox.ImageLabels{CavuVersion: version, AgentVersion: claudecode.Version, CodexVersion: codex.Version}, found: true}}
	previous := detectRuntime
	detectRuntime = func(context.Context, string, *forge.Client) (containerRuntime, error) { return rt, nil }

	t.Cleanup(func() { detectRuntime = previous })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	listener, err := new(net.ListenConfig).Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)

	host := listener.Addr().String()
	_, port, err := net.SplitHostPort(host)
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	reader, writer := io.Pipe()
	defer reader.Close()

	done := make(chan error, 1)

	go func() {
		defer writer.Close()

		done <- runCodex(ctx, []string{"login", "--data-dir", dir, "--port", port}, nil, writer, io.Discard)
	}()

	scan := bufio.NewScanner(reader)
	require.True(t, scan.Scan())
	require.True(t, scan.Scan())
	u, err := url.Parse(scan.Text())
	require.NoError(t, err)
	require.Equal(t, "http://"+host+"/auth/callback", u.Query().Get("redirect_uri"))
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.False(t, confirmSwitch(ctx, strings.NewReader("switch")))
	require.False(t, confirmSwitch(t.Context(), nil))
	require.True(t, confirmSwitch(t.Context(), strings.NewReader("switch")))
	require.False(t, confirmSwitch(t.Context(), strings.NewReader("switch"+strings.Repeat(" ", 50)+"other")))
}
