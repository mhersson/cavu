package runner

import (
	"context"
	"errors"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/store"
)

// DoctorBox starts a fresh read-only phase on the doctor's empty workspace.
type DoctorBox interface {
	Up(context.Context, sandbox.Phase, sidecar.ProxyRequest, func(sidecar.Line)) (sandbox.Container, error)
	Down(context.Context) error
}

// DoctorTurn uses the same disposable proxy as a task, with no task record.
// Its refusal code distinguishes a rejected client from missing permission.
func DoctorTurn(ctx context.Context, box DoctorBox, d driver.Driver, spec driver.Spec, authorize proxy.Authorize, event func(driver.Event)) (driver.Result, string, error) {
	st := &run{driver: d}
	ctx, end := st.begin(ctx)

	ctx, cut := context.WithCancelCause(ctx)
	defer cut(nil)

	s := &session{st: st, cut: cut, progress: func(engine.Progress) {}, proxied: map[string]store.Usage{}}
	st.watching(s.line)

	res, err := s.invoke(ctx, spec, authorize, invocation{
		start: func(ctx context.Context, req sidecar.ProxyRequest) (container, error) {
			return box.Up(ctx, sandbox.PhaseReadOnly, req, st.lines)
		},
		stop:  func(ctx context.Context, _ bool) error { return box.Down(ctx) },
		event: event,
	})

	st.watching(nil)

	// Neither the driver's error text nor its cumulative thread totals
	// describe this turn. The proxy supplies safe identifiers and usage.
	res.Detail = diagnosticText(s.diagnostic)
	res.Usage = nil

	for _, u := range s.proxied {
		res.Usage = append(res.Usage, driver.Usage{Model: u.Model, Input: u.Input, Output: u.Output, CacheRead: u.CacheRead})
	}

	if end() != nil {
		err = errors.Join(err, sandbox.ErrSidecarDown)
	}

	return res, s.failure, err
}
