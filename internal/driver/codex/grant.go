package codex

import (
	"context"

	"github.com/mhersson/cavu/internal/proxy"
)

// Grant binds an invocation to the login that started it. Reconnecting the
// same account authorizes new invocations only.
func (a *Accounts) Grant(ctx context.Context, ref string) (func(context.Context, func() error) (proxy.Authorization, error), error) {
	current, err := a.load(ctx)
	if err != nil {
		return nil, err
	}

	if current.InvalidClient && ref != "" && current.Registration.Reference == ref {
		return nil, ErrInvalidClient
	}

	if ref == "" || current.Registration.Reference != ref || a.state(current) != Connected {
		return nil, ErrReconnect
	}

	generation := current.Generation

	return func(ctx context.Context, reserve func() error) (proxy.Authorization, error) {
		if _, err := a.Access(ctx, ref); err != nil {
			return proxy.Authorization{}, err
		}

		// Finish any network operation outside the lock. The reservation and
		// credential handoff must be ordered against logout and replacement.
		a.mu.Lock()
		defer a.mu.Unlock()

		r, err := a.load(ctx)
		if err != nil {
			return proxy.Authorization{}, err
		}

		if a.closed.Load() || r.Generation != generation || r.Registration.Reference != ref || r.State != Connected || r.PendingIdentity {
			return proxy.Authorization{}, ErrAccountChanged
		}

		// Another invocation may have rotated this same login after Access.
		if r.Tokens.Access == "" || !PlanGranted(r.Tokens) || !a.now().Before(r.Tokens.ExpiresAt) {
			return proxy.Authorization{}, ErrUnavailable
		}

		if err := reserve(); err != nil {
			return proxy.Authorization{}, err
		}

		if err := ctx.Err(); err != nil {
			return proxy.Authorization{}, err
		}

		return proxy.Authorization{Token: r.Tokens.Access, Rejected: a.rejection(ref, generation, r.Tokens.Access)}, nil
	}, nil
}

// A delayed rejection must not invalidate a different login or a rotated token.
func (a *Accounts) rejection(ref string, generation uint64, access string) func(context.Context) error {
	return func(ctx context.Context) error {
		a.mu.Lock()
		defer a.mu.Unlock()

		r, err := a.load(ctx)
		if err != nil || r.Generation != generation || r.Registration.Reference != ref || r.Tokens.Access != access || r.State != Connected {
			return err
		}

		r.Generation++
		r.State, r.Tokens, r.PendingIdentity, r.Rotating = Reconnect, Tokens{}, false, false

		return a.save(ctx, &r)
	}
}
