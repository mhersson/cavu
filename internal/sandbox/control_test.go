package sandbox

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/stretchr/testify/require"
)

type controlPipe struct {
	side      *sidecarProc
	stdin     *io.PipeWriter
	output    chan []byte
	replies   *json.Decoder
	lines     lineLog
	closeOnce sync.Once
}

func (p *controlPipe) Stdin() io.WriteCloser  { return p.stdin }
func (p *controlPipe) Lines() <-chan []byte   { return p.output }
func (*controlPipe) StderrTail() string       { return "private-stderr" }
func (*controlPipe) Stop(time.Duration) error { return nil }
func (*controlPipe) Wait() (int, error)       { return 0, nil }
func (p *controlPipe) close()                 { p.closeOnce.Do(func() { close(p.output) }) }

func startController(ctx context.Context, t *testing.T, authorize proxy.Authorize) (*controlPipe, sidecar.Admission) {
	t.Helper()

	in, send := io.Pipe()
	p := &controlPipe{stdin: send, output: make(chan []byte, 8), replies: json.NewDecoder(in)}
	policy := proxy.Policy{ID: "invocation", Limit: 2, Deadline: time.Now().UTC().Add(time.Minute)}
	req := sidecar.ProxyRequest{Inference: &policy, Authorize: authorize}
	p.side = readSidecar(ctx, Runtime{}, ContainerSpec{}, p, req, p.lines.add)
	timer := time.AfterFunc(5*time.Second, func() { _ = in.Close() })

	t.Cleanup(func() {
		timer.Stop()

		_ = in.Close()

		p.close()
		p.side.stop()
	})

	var bootstrap sidecar.Request
	require.NoError(t, p.replies.Decode(&bootstrap))
	require.Equal(t, &policy, bootstrap.Proxy.Inference)
	require.Nil(t, bootstrap.Proxy.Authorize)

	p.output <- []byte(`{"Type":"ready"}`)

	require.NoError(t, p.side.waitReady(ctx, time.Second))

	return p, sidecar.Admission{ID: policy.ID, Sequence: 1, Deadline: policy.Deadline}
}

func (p *controlPipe) ask(t *testing.T, a sidecar.Admission) {
	t.Helper()

	raw, err := json.Marshal(sidecar.Line{Type: "authorize", Admission: &a})
	require.NoError(t, err)

	p.output <- raw
}

func TestControllerPrivateReplies(t *testing.T) {
	working, release := make(chan struct{}), make(chan struct{})
	p, ask := startController(t.Context(), t, func(ctx context.Context, sequence int) proxy.Authorization {
		if sequence == 1 {
			close(working)

			select {
			case <-ctx.Done():
				return proxy.Authorization{Failure: proxy.Revoked}
			case <-release:
				return proxy.Authorization{Token: "private-token"}
			}
		}

		return proxy.Authorization{Token: "private-token", Failure: proxy.Reconnect}
	})
	p.ask(t, ask)

	select {
	case <-working:
	case <-time.After(time.Second):
		t.Fatal("no authorization")
	}

	p.output <- []byte(`{"Type":"usage","Usage":{"Input":3}}`)

	p.output <- []byte(`{"Type":"inference","Error":"private-error"}`)

	require.Eventually(t, func() bool { return len(p.lines.all()) == 2 }, time.Second, time.Millisecond)
	close(release)

	var reply sidecar.Reply
	require.NoError(t, p.replies.Decode(&reply))
	require.Equal(t, ask, reply.Admission)
	require.Equal(t, "private-token", reply.Token)

	ask.Sequence++
	p.ask(t, ask)
	require.NoError(t, p.replies.Decode(&reply))
	require.Equal(t, ask, reply.Admission)
	require.Equal(t, proxy.Authorization{Failure: proxy.Reconnect}, reply.Authorization)
	require.True(t, p.side.alive())
	require.Equal(t, []sidecar.Line{{Type: "usage", Usage: &proxy.Usage{Input: 3}}, {Type: "inference", Error: proxy.Unavailable}}, p.lines.all())
}

func TestControllerChecksInferenceDiagnostics(t *testing.T) {
	p, _ := startController(t.Context(), t, nil)
	reset := time.Now().UTC().Add(time.Hour)
	d := proxy.Diagnostic{Status: 429, Code: "usage_limit", RequestID: "req_123", ResetsAt: reset}

	for _, line := range []sidecar.Line{
		{Type: "inference", Error: proxy.UsageLimit, Diagnostic: &d, Host: "private"},
		{Type: "inference", Error: proxy.Throttled, Diagnostic: &d},
		{Type: "inference", Error: "private", Diagnostic: &d},
		{Type: "inference", Error: proxy.Restricted, Diagnostic: &proxy.Diagnostic{
			Status: 700, Code: "private\n", Param: "private?detail", RequestID: "private", ResetsAt: reset,
		}},
		{Type: "inference", Error: proxy.RejectedToken, Diagnostic: &proxy.Diagnostic{Status: 401}},
		{Type: "usage", Usage: &proxy.Usage{Input: 3}, Diagnostic: &d},
	} {
		raw, err := json.Marshal(line)
		require.NoError(t, err)

		p.output <- raw
	}

	require.Eventually(t, func() bool { return len(p.lines.all()) == 6 }, time.Second, time.Millisecond)
	require.Equal(t, []sidecar.Line{
		{Type: "inference", Error: proxy.UsageLimit, Diagnostic: &d},
		{Type: "inference", Error: proxy.Throttled, Diagnostic: &proxy.Diagnostic{Status: 429, Code: "usage_limit", RequestID: "req_123"}},
		{Type: "inference", Error: proxy.Unavailable},
		{Type: "inference", Error: proxy.Restricted},
		{Type: "inference", Error: proxy.RejectedToken, Diagnostic: &proxy.Diagnostic{Status: 401}},
		{Type: "usage", Usage: &proxy.Usage{Input: 3}},
	}, p.lines.all())
}

func TestControllerRejectsUnboundRequests(t *testing.T) {
	for _, mode := range []string{"wrong invocation", "wrong sequence", "expired", "extended", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32

			p, a := startController(t.Context(), t, func(ctx context.Context, sequence int) proxy.Authorization {
				calls.Add(1)

				return proxy.Authorization{Token: "private-token"}
			})

			var expect int32

			switch mode {
			case "wrong invocation":
				a.ID = "old"
			case "wrong sequence":
				a.Sequence++
			case "expired":
				a.Deadline = time.Now().Add(-time.Minute)
			case "extended":
				a.Deadline = a.Deadline.Add(time.Second)
			case "duplicate":
				p.ask(t, a)

				expect++

				require.NoError(t, p.replies.Decode(new(sidecar.Reply)))
			}

			p.ask(t, a)
			require.ErrorIs(t, p.replies.Decode(new(sidecar.Reply)), io.EOF)
			require.Equal(t, expect, calls.Load())
			require.Eventually(t, func() bool { return !p.side.alive() }, time.Second, time.Millisecond)
			require.ErrorIs(t, p.side.cause, errControl)
		})
	}
}

func TestControllerCancelsPending(t *testing.T) {
	for _, mode := range []string{"swap", "deadline", "disconnect", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			began, ended := make(chan struct{}), make(chan struct{})
			p, ask := startController(ctx, t, func(call context.Context, _ int) proxy.Authorization {
				close(began)
				<-call.Done()
				close(ended)

				return proxy.Authorization{Token: "private-late"}
			})
			p.ask(t, ask)

			select {
			case <-began:
			case <-time.After(time.Second):
				t.Fatal("no authorization")
			}

			switch mode {
			case "swap":
				go p.side.stop()
			case "deadline":
				cancel()
			case "disconnect":
				p.close()
			case "overlap":
				ask.Sequence++
				p.ask(t, ask)
			}

			require.ErrorIs(t, p.replies.Decode(new(sidecar.Reply)), io.EOF)

			select {
			case <-ended:
			case <-time.After(time.Second):
				t.Fatal("authorization still running")
			}

			p.close()

			select {
			case <-p.side.ended:
			case <-time.After(time.Second):
				t.Fatal("reader still running")
			}

			if mode == "swap" || mode == "deadline" {
				require.Empty(t, p.lines.all())
			} else {
				require.Len(t, errorLines(p.lines.all()), 1)
				require.NotContains(t, p.lines.all()[0].Error, "private-")
			}
		})
	}
}

func TestControllerDrainsUsageAndFailureOnStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	p, a := startController(ctx, t, func(context.Context, int) proxy.Authorization {
		t.Error("authorization after cancellation")

		return proxy.Authorization{}
	})

	cancel()

	p.output <- []byte(`{"Type":"usage","Usage":{"Input":5}}`)

	p.output <- []byte(`{"Type":"inference","Error":"usage_limit"}`)

	p.ask(t, a)
	p.close()
	p.side.stop()
	require.Equal(t, []sidecar.Line{{Type: "usage", Usage: &proxy.Usage{Input: 5}}, {Type: "inference", Error: proxy.UsageLimit}}, p.lines.all())
}
