//go:build integration

package codex_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

func TestProxyRotationAndTurnLimit(t *testing.T) {
	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{Credential: "access-one", Command: "echo 42 > value"},
		mockresponses.Step{Credential: "access-two", Text: `{"done":true}`},
		mockresponses.Step{Credential: "access-three", Command: "cat value"})
	image := sandboxtest.ResponsesImage(t, rt, claudecode.Version, claudecode.SHA512, api.Host)
	f := openFixture(t, rt, image, api)
	neutral := sidecar.ProxyRequest{Guarded: true, AllowHosts: []string{"*.openai.com"}}
	c, err := f.sb.Up(t.Context(), sandbox.PhaseAgent, neutral, nil)
	require.NoError(t, err)
	command(t, c, `git init -q
echo 17 > value
echo 'test "$(cat value)" = 42' > test.sh
git add .
git -c user.name=CAVU -c user.email=cavu@example.com commit -qm base`)

	var n atomic.Int64

	failures := make(chan string, 4)
	session := func(id string, limit int, prior int64) (*client, string) {
		t.Helper()

		standIn := proxy.NewStandIn()
		req := sidecar.ProxyRequest{
			Guarded:   true,
			Inference: &proxy.Policy{ID: id, Model: model, StandIn: standIn, Limit: limit, Deadline: time.Now().Add(5 * time.Hour)},
			Authorize: func(_ context.Context, seq int) proxy.Authorization {
				index := n.Add(1)
				assert.Equal(t, prior+int64(seq), index)

				if index > 3 {
					return proxy.Authorization{Failure: proxy.LimitReached}
				}

				return proxy.Authorization{Token: []string{"access-one", "access-two", "access-three"}[index-1]}
			},
		}
		c, err = f.sb.Up(t.Context(), sandbox.PhaseAgent, req, func(l sidecar.Line) {
			assert.NotContains(t, fmt.Sprint(l), "access-")

			if l.Type == "inference" {
				failures <- l.Error
			}
		})
		require.NoError(t, err)

		return startWithToken(t, c, strings.TrimPrefix(sandbox.BridgeURL, "http://"), false, standIn), standIn
	}

	a, old := session("first", 2, 0)
	a.open(t, "")
	assert.JSONEq(t, `{"done":true}`, a.finish(t, a.begin(t, "done"), "completed"))
	a.close(t)
	require.Len(t, api.Requests(), 2)
	require.EqualValues(t, 2, n.Load())
	require.Empty(t, failures)

	// Hold a process with the old stand-in across a sidecar swap.
	shell, err := c.Start(t.Context(), proc.Command{
		Argv: []string{"sh", "-ec", `echo ready; read -r go; curl --max-time 5 -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $OLD" -d '{}' "$BRIDGE/v1/responses"`},
		Env:  []string{"OLD=" + old, "BRIDGE=" + sandbox.BridgeURL},
	})
	require.NoError(t, err)

	defer func() { _ = shell.Stop(time.Second) }()

	read := func() string {
		select {
		case b := <-shell.Lines():
			return strings.TrimSpace(string(b))
		case <-time.After(10 * time.Second):
			t.Fatal("no response from retained shell")
		}

		return ""
	}
	require.Equal(t, "ready", read())

	check := func(want string) {
		t.Helper()
		command(t, c, fmt.Sprintf(`test "$(curl --max-time 5 -s -o /dev/null -w '%%{http_code}' -H 'Authorization: Bearer %s' -d '{}' %s/v1/responses)" = '%s'`, old, sandbox.BridgeURL, want))
	}
	c, err = f.sb.Up(t.Context(), sandbox.PhaseAgent, neutral, nil)
	require.NoError(t, err)
	_, err = fmt.Fprintln(shell.Stdin(), "go")
	require.NoError(t, err)
	require.Equal(t, "404", read())
	f.verify(t, engine.ResultPassed)

	b, _ := session("second", 1, 2)

	check("401")
	b.open(t, a.thread)
	b.finish(t, b.begin(t, "done"), "failed")
	b.close(t)

	select {
	case reason := <-failures:
		require.Equal(t, proxy.LimitReached, reason)
	case <-time.After(5 * time.Second):
		t.Fatal("missing proxy refusal")
	}

	require.EqualValues(t, 3, n.Load())
	require.Len(t, api.Requests(), 3)

	for _, request := range api.Requests() {
		require.True(t, request.Admitted)
	}
}
