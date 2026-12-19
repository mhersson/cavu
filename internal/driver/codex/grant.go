package codex

import "context"

// Grant binds an invocation to the login that started it. Reconnecting the
// same account authorizes new invocations only.
func (a *Accounts) Grant(ctx context.Context, ref string) (func(context.Context, func() error) (string, error), error) {
	current, err := a.load(ctx)
	if err != nil {
		return nil, err
	}

	if ref == "" || current.Registration.Reference != ref || a.state(current) != Connected {
		return nil, ErrReconnect
	}

	generation := current.Generation

	return func(ctx context.Context, reserve func() error) (string, error) {
		if _, err := a.Access(ctx, ref); err != nil {
			return "", err
		}

		// Finish any network operation outside the lock. The reservation and
		// credential handoff must be ordered against logout and replacement.
		a.mu.Lock()
		defer a.mu.Unlock()

		r, err := a.load(ctx)
		if err != nil {
			return "", err
		}

		if a.closed.Load() || r.Generation != generation || r.Registration.Reference != ref || r.State != Connected || r.PendingIdentity {
			return "", ErrAccountChanged
		}

		// Another invocation may have rotated this same login after Access.
		if r.Tokens.Access == "" || !PlanGranted(r.Tokens) || !a.now().Before(r.Tokens.ExpiresAt) {
			return "", ErrUnavailable
		}

		if err := reserve(); err != nil {
			return "", err
		}

		if err := ctx.Err(); err != nil {
			return "", err
		}

		return r.Tokens.Access, nil
	}, nil
}
