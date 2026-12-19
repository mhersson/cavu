package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/proxy"
	"github.com/stretchr/testify/require"
)

func controlFixture(t *testing.T) (*running, proxy.Authorize, string) {
	t.Helper()

	stdin, send := io.Pipe()
	out := &syncBuffer{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(func() { cancel(); _ = send.Close() })
	socket := filepath.Join(shortDir(t), "model.sock")
	bootstrap := Request{Proxy: &ProxyRequest{
		Socket:    socket,
		Inference: &proxy.Policy{ID: "invocation", StandIn: "placeholder", Model: "test", Limit: 2, Deadline: time.Now().Add(5 * time.Hour)},
	}}
	factoryCall := make(chan proxy.Authorize, 1)
	factory := func(p proxy.Policy, authorize proxy.Authorize, usage func(proxy.Usage), failure func(string, proxy.Diagnostic)) (http.Handler, error) {
		factoryCall <- authorize

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			approval := authorize(r.Context(), 1)
			if approval.Token == "private-token" {
				usage(proxy.Usage{Model: p.Model, Input: 5})
				w.WriteHeader(http.StatusNoContent)

				return
			}

			failure(approval.Failure, proxy.Diagnostic{})
			w.WriteHeader(http.StatusForbidden)
		}), nil
	}

	done := make(chan error, 1)
	go func() { done <- RunWithInference(ctx, stdin, out, factory, func(string) bool { return true }) }()

	require.NoError(t, json.NewEncoder(send).Encode(bootstrap))
	out.waitFor(t, "ready")

	return &running{stdin: send, stdout: out, done: done}, <-factoryCall, socket
}

func TestControlStream(t *testing.T) {
	run, authorize, socket := controlFixture(t)
	status := make(chan int, 1)

	go func() {
		res, err := unixClient(socket, false).Get("http://model.invalid/v1/test")
		if err != nil {
			status <- 0

			return
		}
		defer res.Body.Close()

		status <- res.StatusCode
	}()

	line := run.stdout.waitFor(t, "authorize")
	require.NotNil(t, line.Admission)
	require.Equal(t, 1, line.Admission.Sequence)
	require.Equal(t, "invocation", line.Admission.ID)
	require.Positive(t, time.Until(line.Admission.Deadline))
	require.Equal(t, proxy.Revoked, authorize(t.Context(), 2).Failure)
	require.NoError(t, json.NewEncoder(run.stdin).Encode(line.Admission.Result(proxy.Authorization{Token: "private-token"})))
	require.Equal(t, http.StatusNoContent, <-status)
	require.EqualValues(t, 5, run.stdout.waitFor(t, "usage").Usage.Input)
	require.Equal(t, proxy.Revoked, authorize(t.Context(), 1).Failure)
	require.Equal(t, proxy.Revoked, authorize(t.Context(), 3).Failure)

	result := make(chan proxy.Authorization, 1)
	go func() { result <- authorize(t.Context(), 2) }()

	var next *Admission

	require.Eventually(t, func() bool {
		for _, l := range run.stdout.lines() {
			if l.Admission != nil && l.Admission.Sequence == 2 {
				next = l.Admission

				return true
			}
		}

		return false
	}, time.Second, time.Millisecond)
	require.NoError(t, json.NewEncoder(run.stdin).Encode(next.Result(proxy.Authorization{Token: "private-next"})))
	require.Equal(t, proxy.Authorization{Token: "private-next"}, <-result)
	require.NoError(t, run.stop(t))
	require.NotContains(t, run.stdout.buf.String(), "private-")
}

func TestControlRefusesInvalidReply(t *testing.T) {
	for _, mode := range []string{"other", "sequence", "later", "malformed", "oversize", "disconnect", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			run, authorize, _ := controlFixture(t)

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			result := make(chan proxy.Authorization, 1)
			go func() { result <- authorize(ctx, 1) }()

			line := run.stdout.waitFor(t, "authorize")
			require.NotNil(t, line.Admission)
			reply := line.Admission.Result(proxy.Authorization{Token: "private-token"})
			send := true

			switch mode {
			case "other":
				reply.ID = "old"
			case "sequence":
				reply.Sequence++
			case "later":
				reply.Deadline = reply.Deadline.Add(time.Second)
			case "malformed":
				send = false
				_, _ = io.WriteString(run.stdin, "private-token\n")
			case "oversize":
				send = false
				_, _ = run.stdin.Write(bytes.Repeat([]byte("x"), MaxReply))
			case "disconnect":
				send = false

				require.NoError(t, run.stdin.Close())
			case "cancel":
				send = false

				cancel()
			}

			if send {
				require.NoError(t, json.NewEncoder(run.stdin).Encode(reply))
			}

			require.Equal(t, proxy.Authorization{Failure: proxy.Revoked}, <-result)

			err := run.stop(t)
			if mode == "disconnect" || mode == "cancel" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "private-token")
			}

			require.NotContains(t, run.stdout.buf.String(), "private-token")
		})
	}
}

func TestControlRefusesUnknownFailuresAndBadTokens(t *testing.T) {
	reply := (Admission{}).Result(proxy.Authorization{Token: "private-token", Rejected: func(context.Context) error { return nil }})
	require.Nil(t, reply.Rejected)

	for _, v := range []proxy.Authorization{
		{Token: strings.Repeat("x", MaxReply)},
		{Token: "secret\r\nnew-line"},
		{Failure: "secret", Token: "secret"},
		{},
	} {
		require.Equal(t, proxy.Authorization{Failure: proxy.Unavailable}, (Admission{}).Result(v).Authorization)
	}

	for _, p := range []*ProxyRequest{{Guarded: true}, {Inference: &proxy.Policy{ID: "invocation"}}} {
		p.Socket = filepath.Join(shortDir(t), "model.sock")
		err := Run(t.Context(), encode(t, Request{Proxy: p}), io.Discard)
		require.Error(t, err)
	}
}
