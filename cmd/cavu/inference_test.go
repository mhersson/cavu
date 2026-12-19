package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/stretchr/testify/require"
)

func TestControllerOnlyReleasesReservedAccess(t *testing.T) {
	ctx := t.Context()
	a, err := openApp(ctx, t.TempDir())
	require.NoError(t, err)

	defer a.close()

	a.accounts = codex.NewAccounts(a.vault, func(_ context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		require.Equal(t, codex.ExchangeCode, req.Operation)

		return codex.AccountReply{
			Registration: codex.Registration{ClientID: "issued", Subject: "subject"},
			Tokens:       codex.Tokens{Access: "private-access", Refresh: "private-refresh", ID: "private-id", Scope: "chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(time.Hour)},
		}, nil
	})
	candidate, err := a.accounts.Enroll(ctx, codex.Exchange{ClientID: "issued"}, true)
	require.NoError(t, err)
	require.NoError(t, a.accounts.Activate(ctx, candidate))
	claim := engine.InferenceClaim{TaskID: 1, RunID: 2, ID: "work", Connection: candidate.Registration.Reference, Limit: 1, Model: "model"}
	calls := 0
	authorize, err := bindInference(ctx, a.accounts, claim, func(_ context.Context, c engine.InferenceClaim, seq int) error {
		calls++

		require.Equal(t, claim, c)

		switch seq {
		case 1:
			return nil
		case 2:
			return engine.ErrInferenceLimit
		case 3:
			return engine.ErrInferenceStale
		case 5:
			return engine.ErrInferencePaused
		default:
			return errors.New("private-error")
		}
	})
	require.NoError(t, err)

	for i, want := range []proxy.Authorization{{Token: "private-access"}, {Failure: proxy.LimitReached}, {Failure: proxy.Revoked}, {Failure: proxy.Unavailable}, {Failure: proxy.Paused}} {
		got := authorize(ctx, i+1)
		require.Equal(t, want.Token, got.Token)
		require.Equal(t, want.Failure, got.Failure)
		require.Equal(t, got.Token != "", got.Rejected != nil)
	}

	require.Equal(t, 5, calls)

	_, err = a.openInference(ctx, a.actions(), sandbox.ImageName(version), claim)
	require.Error(t, err)
	require.NoError(t, a.lock(roleVerb))

	rt := &fakeRuntime{}
	useFakeRuntime(t, rt)

	_, err = a.openInference(ctx, a.actions(), "custom", claim)
	require.Error(t, err)

	a.image = "override"
	_, err = a.openInference(ctx, a.actions(), sandbox.ImageName(version), claim)
	require.Error(t, err)
	require.Empty(t, rt.image)
}
