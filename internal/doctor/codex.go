package doctor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/prompts"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/runner"
	"github.com/mhersson/cavu/internal/sandbox"
)

const (
	// CodexRequests covers a tool call, its answer and one resumed answer.
	CodexRequests   = 3
	accountFix      = "check ChatGPT plan eligibility and app permissions, then run cavu codex login and approve plan use"
	registrationFix = "check the ChatGPT client registration before reconnecting, or replace it with cavu codex login --new-account"
	vaultFix        = "check the data directory, its permissions and the matching master.key before retrying"
	grantFix        = "stop the CAVU server and run cavu doctor with this build's sandbox image"
	proxyFix        = "check the container runtime and the sidecar bridge, then rebuild with cavu image build"
	modelFix        = "run cavu codex status --models and check the model and effort for each role"
	serviceFix      = "check the container network and CA bundle, then retry when the service is available"
)

func validModels(c engine.RunConfig) bool {
	a := c.Agent

	return codex.ValidModel(a.Model, a.Effort) && codex.ValidModel(a.Review.Model, a.Review.Effort) && codex.ValidModel(a.Strong.Model, a.Strong.Effort)
}

func (r *doctor) codexEndpoint(ctx context.Context, spec driver.Spec) Check {
	var (
		thread string
		bound  atomic.Bool
	)

	spec.BindThread = func(_ context.Context, id string) error {
		if id == "" || thread != "" {
			return engine.ErrInferenceStale
		}

		thread = id

		bound.Store(true)

		return nil
	}
	spec.MessageID, spec.MaxTurns = engine.NewSessionID(), CodexRequests-1

	first := r.codexTurn(ctx, spec, func(ctx context.Context, seq int) proxy.Authorization {
		if !bound.Load() {
			return proxy.Authorization{Failure: proxy.Revoked}
		}

		return r.Authorize(ctx, seq)
	})
	if !first.OK {
		return first
	}

	prompt, err := prompts.Render(prompts.DoctorResume, nil)
	if err != nil {
		return failed(err, buildFix)
	}

	spec.Prompt, spec.SessionID, spec.Resume = prompt, "", spec.SessionID
	spec.ThreadID, spec.BindThread = thread, nil
	spec.MessageID, spec.MaxTurns = engine.NewSessionID(), 1

	return r.codexTurn(ctx, spec, func(ctx context.Context, seq int) proxy.Authorization {
		return r.Authorize(ctx, CodexRequests-1+seq)
	})
}

func (r *doctor) codexTurn(ctx context.Context, spec driver.Spec, authorize proxy.Authorize) Check {
	var (
		tool              string
		called, completed int
	)

	res, refusal, err := runner.DoctorTurn(ctx, r.box, r.driver, spec, authorize, func(e driver.Event) {
		switch e.Kind {
		case driver.KindToolUse:
			called++
			tool = e.ToolID
		case driver.KindToolResult:
			if tool != "" && tool == e.ToolID && !e.ToolError {
				completed++
			}
		}
	})

	if ctx.Err() != nil {
		return Check{Detail: "Codex check interrupted or timed out", Fix: serviceFix}
	}

	if refusal == proxy.Registration {
		return Check{Detail: "ChatGPT client registration rejected" + res.Detail, Fix: registrationFix}
	}

	if refusal != "" {
		return codexFailure(res)
	}

	if errors.Is(err, codex.ErrStart) {
		return Check{Detail: "Codex app-server could not start in the sandbox", Fix: buildFix}
	}

	if err != nil {
		return sandboxFailure(err)
	}

	if res.Reason != driver.ReasonDone || res.IsError {
		return codexFailure(res)
	}

	var answer struct{ Status, Summary string }
	if res.SessionID != cmp.Or(spec.SessionID, spec.Resume) || res.Turns != spec.MaxTurns ||
		json.Unmarshal(res.Structured, &answer) != nil || answer.Status != engine.OutcomeDone {
		return Check{Detail: "Codex did not complete the expected requests with a valid answer", Fix: modelFix}
	}

	if spec.Resume == "" {
		if called != 1 || completed != 1 {
			return Check{Detail: "Codex did not stream one successful tool call", Fix: modelFix}
		}

		return Check{OK: true}
	}

	if called != 0 || answer.Summary != "cavu" {
		return Check{Detail: "Codex did not recall the tool result on resume", Fix: modelFix}
	}

	for _, u := range res.Usage {
		if u.CacheRead > 0 {
			return Check{OK: true, Detail: "Codex tool call, structured answer and resume passed"}
		}
	}

	return Check{OK: true, Warning: true, Detail: "Codex resumed without a reported prompt cache read"}
}

// Wrapped errors can contain runtime output, file names or tool text.
func sandboxFailure(err error) Check {
	switch {
	case errors.Is(err, sandbox.ErrSidecarDown):
		return Check{Detail: "the sandbox cannot reach its proxy", Fix: proxyFix}
	case errors.Is(err, sandbox.ErrNotIsolated):
		return Check{Detail: "the sandbox failed its isolation check", Fix: "check the runtime's network isolation, mounts and environment"}
	case errors.Is(err, sandbox.ErrOutOfMemory):
		return Check{Detail: "the sandbox ran out of memory", Fix: "increase the memory available to the container runtime"}
	case errors.Is(err, context.DeadlineExceeded):
		return Check{Detail: "the sandbox timed out", Fix: runtimeFix}
	default:
		return Check{Detail: "the runtime could not run the Codex sandbox check", Fix: runtimeFix}
	}
}

func codexFailure(res driver.Result) Check {
	var detail, fix string

	switch res.Reason {
	case driver.ReasonRestricted, driver.ReasonAuth:
		detail, fix = "ChatGPT plan access refused", accountFix
	case driver.ReasonUsageLimit:
		detail, fix = "ChatGPT usage limit reached", "check plan usage and app limits, then retry after the limit resets"
	case driver.ReasonUnsupported, driver.ReasonMaxTurns:
		detail, fix = "Codex could not complete the check with the selected model", modelFix
	case driver.ReasonEndpoint, driver.ReasonEndpointFailed:
		detail, fix = "Codex service unavailable", serviceFix
	case driver.ReasonResumeRefused:
		detail, fix = "Codex could not resume the saved thread", "check the runtime's home volume and rebuild with cavu image build"
	default:
		detail, fix = "Codex did not return a valid result", "check the sandbox image, model_work and effort_work"
	}

	return Check{Detail: detail + res.Detail, Fix: fix}
}
