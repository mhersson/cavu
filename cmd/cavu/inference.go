package main

import (
	"context"
	"errors"

	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
)

func (a *app) openInference(ctx context.Context, owner *engine.Loop, image string, claim engine.InferenceClaim) (proxy.Authorize, error) {
	if a.held == nil || image != sandbox.ImageName(version) || a.image != "" {
		return nil, errors.New("use the checked CAVU image and runtime lock for Codex")
	}

	rt, err := a.runtime(ctx)
	if err != nil {
		return nil, err
	}

	if err := a.checkImage(ctx, rt); err != nil {
		return nil, err
	}

	bound := a.actions()
	bound.Paused = owner.Paused
	bound.CodexConnection = a.accounts.Connection

	return bindInference(ctx, a.accounts, claim, bound.ReserveInference)
}

func bindInference(ctx context.Context, accounts *codex.Accounts, claim engine.InferenceClaim, reserve func(context.Context, engine.InferenceClaim, int) error) (proxy.Authorize, error) {
	grant, err := accounts.Grant(ctx, claim.Connection)
	if err != nil {
		return nil, err
	}

	return func(ctx context.Context, sequence int) proxy.Authorization {
		auth, err := grant(ctx, func() error { return reserve(ctx, claim, sequence) })
		switch {
		case err == nil:
			return auth
		case errors.Is(err, engine.ErrInferenceLimit):
			return proxy.Authorization{Failure: proxy.LimitReached}
		case errors.Is(err, engine.ErrInferenceStale), errors.Is(err, context.Canceled):
			return proxy.Authorization{Failure: proxy.Revoked}
		case errors.Is(err, engine.ErrInferencePaused):
			return proxy.Authorization{Failure: proxy.Paused}
		case errors.Is(err, codex.ErrInvalidClient):
			return proxy.Authorization{Failure: proxy.Registration}
		case errors.Is(err, codex.ErrDeclined):
			return proxy.Authorization{Failure: proxy.Restricted}
		case errors.Is(err, codex.ErrAccountChanged), errors.Is(err, codex.ErrReconnect):
			return proxy.Authorization{Failure: proxy.Reconnect}
		default:
			return proxy.Authorization{Failure: proxy.Unavailable}
		}
	}, nil
}
