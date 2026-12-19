package runner

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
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

	if s.admitted >= claim.Limit {
		return driver.Result{Reason: driver.ReasonMaxTurns, Turns: s.admitted}, nil
	}

	authorize, err := st.r.OpenInference(ctx, s.c.Image, claim)
	if err != nil {
		return driver.Result{}, err
	}

	return s.invoke(ctx, spec, authorize, invocation{
		start: func(ctx context.Context, req sidecar.ProxyRequest) (container, error) {
			return st.up(ctx, st.phase, req)
		},
		stop: func(ctx context.Context, discard bool) error {
			if discard {
				return st.down(ctx)
			}

			var err error

			st.agent, err = st.up(ctx, st.phase, st.req)

			return err
		},
		event: s.event,
	})
}

// The doctor discards the phase after every turn. A task can keep the
// container, but must replace the proxy to terminate any open stream.
type invocation struct {
	start func(context.Context, sidecar.ProxyRequest) (container, error)
	stop  func(context.Context, bool) error
	event func(driver.Event)
}

func (s *session) invoke(ctx context.Context, spec driver.Spec, authorize proxy.Authorize, in invocation) (driver.Result, error) {
	st := s.st
	left := spec.MaxTurns - s.admitted

	deadline, ok := ctx.Deadline()
	if authorize == nil || !ok || left <= 0 {
		return driver.Result{}, errInference
	}

	grant := &proxy.Policy{ID: rand.Text(), StandIn: proxy.NewStandIn(), Model: spec.Model, Deadline: deadline, Limit: left, WebTools: spec.WebTools, Screen: spec.NoTools}
	req := st.req
	req.Guarded, req.Inference = true, grant
	base := s.admitted

	var (
		live          atomic.Bool
		rejected      func(context.Context) error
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
			s.mu.Lock()
			rejected, reply.Rejected = reply.Rejected, nil
			s.mu.Unlock()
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

	var err error

	st.agent, err = in.start(runCtx, req)
	if err != nil {
		return driver.Result{}, maskErr(err, s.mask)
	}

	live.Store(true)

	dr, runErr := st.driver.Run(ctx, st.agent, spec, in.event)

	live.Store(false)

	// A request still pending at revocation cannot change a completed result.
	s.mu.Lock()
	s.cut = nil
	s.draining = runErr == nil && (dr.Reason != driver.ReasonDone || spec.NoTools)
	s.mu.Unlock()
	revoke()

	err = in.stop(ctx, ctx.Err() != nil || runErr != nil || spec.NoTools)

	s.admitted = base + int(count.Load())
	dr.Turns, dr.CostMissing = s.admitted, s.admitted > 0

	s.mu.Lock()
	failure, diagnostic, reject := s.failure, s.diagnostic, rejected
	s.draining = false
	s.mu.Unlock()

	if failure != "" {
		dr.Reason, dr.Detail = inferenceFailure(failure, diagnostic)
		dr.Detail += diagnosticText(diagnostic)

		dr.RateLimit = nil
		if failure == proxy.UsageLimit && !diagnostic.ResetsAt.IsZero() {
			dr.RateLimit = &driver.RateLimit{ResetsAt: diagnostic.ResetsAt}
		}

		if failure == proxy.RejectedToken && reject != nil {
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()

			err = errors.Join(err, reject(save))
		}

		runErr = nil
	}

	if ctx.Err() != nil {
		runErr = nil
	}

	return dr, maskErr(errors.Join(runErr, err), s.mask)
}

func inferenceFailure(failure string, diagnostic proxy.Diagnostic) (string, string) {
	switch failure {
	case proxy.LimitReached:
		return driver.ReasonMaxTurns, ""
	case proxy.UsageLimit:
		return driver.ReasonUsageLimit, "Check plan usage and any app-specific limits."
	case proxy.Reconnect, proxy.RejectedToken:
		return driver.ReasonRestricted, "Reconnect the account and approve plan use."
	case proxy.InvalidRequest:
		if diagnostic.Status == 0 {
			return driver.ReasonUnsupported, "CAVU blocked the request before sending it. Report the diagnostic code and agent version, then retry after updating CAVU."
		}

		return driver.ReasonUnsupported, "The endpoint rejected the request. Check the model, tools and input format."
	case proxy.Paused:
		return driver.ReasonPaused, "Another task paused this connection."
	case proxy.Registration:
		return driver.ReasonRestricted, "Check the client registration before signing in again."
	case proxy.Restricted:
		return driver.ReasonRestricted, "Check app permissions, account eligibility and workspace policy before retrying."
	case proxy.Throttled:
		return driver.ReasonEndpointFailed, "The service is throttling requests. Retry later."
	default:
		return driver.ReasonEndpointFailed, "The model request could not be completed. Retry later."
	}
}

func diagnosticText(d proxy.Diagnostic) string {
	var fields []string
	if d.Status != 0 {
		fields = append(fields, fmt.Sprintf("HTTP %d", d.Status))
	}

	if d.Code != "" {
		fields = append(fields, d.Code)
	}

	if d.Param != "" {
		fields = append(fields, "parameter "+d.Param)
	}

	if d.RequestID != "" {
		fields = append(fields, "request "+d.RequestID)
	}

	if len(fields) == 0 {
		return ""
	}

	return " (" + strings.Join(fields, ", ") + ")"
}
