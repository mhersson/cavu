package runner

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
)

var errInference = errors.New("the inference proxy stopped the session")

func (s *session) runGranted(ctx context.Context, spec driver.Spec) (driver.Result, error) {
	st, claim := s.st, s.c.Claim
	if s.c.WithoutModel || st.r.OpenInference == nil || claim.ID == "" || claim.Connection != s.c.Connection ||
		claim.Model != spec.Model || claim.Screen != spec.NoTools || claim.Limit != spec.MaxTurns ||
		(!claim.Screen && (claim.TaskID != s.c.TaskID || claim.RunID != s.c.RunID ||
			claim.MessageID == "" || claim.MessageID != spec.MessageID || claim.SessionID != cmp.Or(spec.SessionID, spec.Resume))) {
		return driver.Result{}, errors.New("runner: missing or mismatched inference grant")
	}

	left := claim.Limit - s.admitted
	if left <= 0 {
		return driver.Result{Reason: driver.ReasonMaxTurns, Turns: s.admitted}, nil
	}

	authorize, err := st.r.OpenInference(ctx, s.c.Image, claim)
	if err != nil {
		return driver.Result{}, err
	}

	if authorize == nil {
		return driver.Result{}, errInference
	}

	deadline, _ := ctx.Deadline()
	grant := &proxy.Policy{ID: rand.Text(), StandIn: proxy.NewStandIn(), Model: spec.Model, Deadline: deadline, Limit: left, WebTools: spec.WebTools, Screen: spec.NoTools}
	req := st.req
	req.Guarded, req.Inference = true, grant
	base := s.admitted

	var (
		live          atomic.Bool
		issued, count atomic.Int64
	)

	runCtx, revoke := context.WithCancel(ctx)
	defer revoke()

	// A phase container can run commands both before and after Driver.Run.
	// Even a pending request loses its authority at this boundary.
	req.Authorize = func(request context.Context, seq int) proxy.Authorization {
		if !live.Load() || runCtx.Err() != nil || seq < 1 || seq > left || int64(seq) != count.Load()+1 || !issued.CompareAndSwap(int64(seq-1), int64(seq)) {
			return proxy.Authorization{Failure: proxy.Revoked}
		}

		permitCtx, cancel := context.WithCancel(request)
		defer cancel()

		unlink := context.AfterFunc(runCtx, cancel)
		defer unlink()

		reply := authorize(permitCtx, base+seq)
		if reply.Failure == "" && reply.Token != "" {
			count.Add(1)
		}

		if !live.Load() || runCtx.Err() != nil || permitCtx.Err() != nil {
			return proxy.Authorization{Failure: proxy.Revoked}
		}

		return reply
	}

	st.standIn = grant.StandIn
	s.mask = masker(s.c, grant.StandIn)
	spec.Auth.Token, spec.Auth.BaseURL = grant.StandIn, sandbox.BridgeURL

	st.agent, err = st.up(runCtx, st.phase, req)
	if err != nil {
		return driver.Result{}, maskErr(err, s.mask)
	}

	live.Store(true)

	dr, runErr := st.driver.Run(ctx, st.agent, spec, s.event)

	live.Store(false)

	// A request still pending at revocation cannot change a completed result.
	s.mu.Lock()
	s.cut = nil
	s.mu.Unlock()
	revoke()

	// Replacing the proxy also terminates any upstream stream still open.
	if ctx.Err() != nil || runErr != nil || spec.NoTools {
		err = st.down(ctx)
	} else {
		st.agent, err = st.up(ctx, st.phase, st.req)
	}

	s.admitted = base + int(count.Load())
	dr.Turns = s.admitted

	s.mu.Lock()
	failure := s.failure
	s.mu.Unlock()

	if failure != "" {
		dr.Reason, dr.Detail = inferenceFailure(failure)
		runErr = nil
	}

	if ctx.Err() != nil {
		runErr = nil
	}

	return dr, maskErr(errors.Join(runErr, err), s.mask)
}

func inferenceFailure(failure string) (string, string) {
	switch failure {
	case proxy.LimitReached:
		return driver.ReasonMaxTurns, ""
	case proxy.UsageLimit:
		return driver.ReasonUsageLimit, ""
	case proxy.Reconnect:
		return driver.ReasonAuth, "Reconnect the ChatGPT account and approve plan use."
	case proxy.InvalidRequest:
		return driver.ReasonEndpoint, "Check the selected model and supported tools."
	default:
		return driver.ReasonEndpointFailed, "The model request could not be completed. Retry later."
	}
}
