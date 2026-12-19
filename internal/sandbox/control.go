package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/mhersson/cavu/internal/sidecar"
)

var errControl = errors.New("model authorization channel closed")

// The reader never waits for an account renewal or an input pipe. One
// controller writes both the initial request and all private replies.
type authorizationStream struct {
	requests   chan sidecar.Admission
	pending    atomic.Bool
	sequence   int // reader only
	parentDone <-chan struct{}
	revoke     context.CancelFunc
}

func (sc *sidecarProc) startInput(parent context.Context) {
	if sc.req.Inference == nil {
		go func() { _ = json.NewEncoder(sc.p.Stdin()).Encode(sidecar.Request{Proxy: &sc.req}) }()

		return
	}

	ctx, cancel := context.WithDeadline(parent, sc.req.Inference.Deadline)
	sc.control = &authorizationStream{
		requests:   make(chan sidecar.Admission, 1),
		parentDone: parent.Done(), revoke: cancel,
	}

	// A stalled pipe must not keep a grant alive after the session ends.
	context.AfterFunc(ctx, func() { _ = sc.p.Stdin().Close() })
	go sc.writeReplies(ctx)
}

func (sc *sidecarProc) expired() bool {
	if sc.control == nil {
		return false
	}

	select {
	case <-sc.control.parentDone:
		return true
	default:
		return !time.Now().Before(sc.req.Inference.Deadline)
	}
}

func (sc *sidecarProc) revoke() {
	if sc.control != nil {
		sc.control.revoke()
	}
}

func (sc *sidecarProc) dispatch(a *sidecar.Admission) bool {
	c, p := sc.control, sc.req.Inference
	if c == nil || sc.req.Authorize == nil || !sc.isReady() || !sc.alive() || sc.stopping.Load() || sc.expired() ||
		a == nil || a.ID != p.ID || a.Sequence != c.sequence+1 || a.Sequence > p.Limit || a.Deadline.After(p.Deadline) ||
		!time.Now().Before(a.Deadline) || !c.pending.CompareAndSwap(false, true) {
		return false
	}

	c.sequence = a.Sequence
	c.requests <- *a

	return true
}

func (sc *sidecarProc) writeReplies(ctx context.Context) {
	defer sc.revoke()

	enc := json.NewEncoder(sc.p.Stdin())
	if err := enc.Encode(sidecar.Request{Proxy: &sc.req}); err != nil {
		return
	}

	for range sc.req.Inference.Limit {
		select {
		case <-ctx.Done():
			return
		case a := <-sc.control.requests:
			if ctx.Err() != nil || !time.Now().Before(a.Deadline) {
				return
			}

			call, cancel := context.WithTimeout(ctx, min(time.Until(a.Deadline), sidecar.AuthorizationTimeout))
			reply := a.Result(sc.req.Authorize(call, a.Sequence))
			err := call.Err()

			cancel()

			if err != nil || ctx.Err() != nil || sc.stopping.Load() || !sc.alive() || !time.Now().Before(a.Deadline) {
				return
			}

			sc.control.pending.Store(false)

			if enc.Encode(reply) != nil {
				return
			}
		}
	}

	// The final admitted response may still be streaming.
	<-ctx.Done()
}
