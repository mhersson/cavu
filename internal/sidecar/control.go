package sidecar

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/mhersson/cavu/internal/proxy"
)

const (
	// AuthorizationTimeout allows for renewal and its durable save.
	AuthorizationTimeout = 2 * time.Minute
	MaxReply             = 128 << 10
)

var (
	errControl = errors.New("proxy: invalid authorization reply")
	bearer     = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

// Admission identifies one attempt. Credentials flow only in the
// opposite direction, in a Reply on the private input pipe.
type Admission struct {
	ID       string
	Sequence int
	Deadline time.Time
}

type Reply struct {
	Admission
	proxy.Authorization
}

// Failure permits only protocol codes on the progress stream.
func Failure(code string) string {
	switch code {
	case proxy.LimitReached, proxy.Unavailable, proxy.Reconnect, proxy.InvalidRequest, proxy.UsageLimit, proxy.Revoked,
		proxy.Restricted, proxy.Throttled, proxy.RejectedToken, proxy.Paused, proxy.Registration:
		return code
	default:
		return proxy.Unavailable
	}
}

// InferenceFailure is the only progress line that may carry a diagnostic.
func InferenceFailure(reason string, diagnostic *proxy.Diagnostic) Line {
	line := Line{Type: "inference", Error: Failure(reason)}
	if diagnostic != nil && line.Error == reason {
		if d := diagnostic.Safe(reason); d != (proxy.Diagnostic{}) {
			line.Diagnostic = &d
		}
	}

	return line
}

// Result caps the private message and keeps failure separate from success.
func (a Admission) Result(auth proxy.Authorization) Reply {
	auth.Rejected = nil

	switch {
	case auth.Failure != "":
		auth = proxy.Authorization{Failure: Failure(auth.Failure)}
	case len(auth.Token) > MaxReply/2 || !bearer.MatchString(auth.Token):
		auth = proxy.Authorization{Failure: proxy.Unavailable}
	}

	return Reply{a, auth}
}

type waiter struct {
	ask    Admission
	answer chan proxy.Authorization
}

// The adapter serializes validated calls. A cancelled waiter ends this
// grant so its late response can never be spent by another call.
type control struct {
	policy  proxy.Policy
	out     *writer
	done    <-chan struct{}
	revoke  context.CancelFunc
	waiting atomic.Pointer[waiter]
	last    atomic.Int64
}

func (c *control) authorize(ctx context.Context, sequence int) proxy.Authorization {
	refused := proxy.Authorization{Failure: proxy.Revoked}
	if sequence <= 0 || sequence > c.policy.Limit || ctx.Err() != nil {
		return refused
	}

	ctx, cancel := context.WithTimeout(ctx, AuthorizationTimeout)
	defer cancel()

	deadline, _ := ctx.Deadline()
	if c.policy.Deadline.Before(deadline) {
		deadline = c.policy.Deadline
	}

	next := &waiter{ask: Admission{ID: c.policy.ID, Sequence: sequence, Deadline: deadline.UTC()}, answer: make(chan proxy.Authorization, 1)}
	if !c.waiting.CompareAndSwap(nil, next) {
		return refused
	}
	defer c.waiting.Store(nil)

	if !time.Now().Before(deadline) || !c.last.CompareAndSwap(int64(sequence-1), int64(sequence)) {
		return refused
	}

	select {
	case <-c.done:
		return refused
	default:
	}

	go c.out.write(Line{Type: "authorize", Admission: &next.ask})

	select {
	case <-c.done:
	case <-ctx.Done():
		c.revoke()
	case auth := <-next.answer:
		if ctx.Err() == nil && time.Now().Before(deadline) {
			select {
			case <-c.done:
			default:
				return auth
			}
		}
	}

	return refused
}

func (c *control) read(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, MaxReply)

	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}

		var reply Reply

		w := c.waiting.Load()
		if w == nil || json.Unmarshal(sc.Bytes(), &reply) != nil || reply.ID != w.ask.ID || reply.Sequence != w.ask.Sequence ||
			!reply.Deadline.Equal(w.ask.Deadline) || !time.Now().Before(reply.Deadline) {
			return errControl
		}

		select {
		case w.answer <- reply.Admission.Result(reply.Authorization).Authorization:
		default:
			return errControl
		}
	}

	if sc.Err() != nil {
		return errControl
	}

	return nil
}
