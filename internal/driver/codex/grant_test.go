package codex

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGrantBindsLoginAcrossRotation(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	first := f.reply(1)
	id := f.connect(t, first)
	grant, err := f.Grant(ctx, id.Reference)
	require.NoError(t, err)

	count := 0
	admit := func() error {
		count++

		return nil
	}
	access, err := grant(ctx, admit)
	require.NoError(t, err)
	require.Equal(t, first.Tokens.Access, access.Token)

	f.clock = first.Tokens.ExpiresAt
	f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
		if req.Operation == Revoke {
			return AccountReply{}, nil
		}

		require.Equal(t, Renew, req.Operation)

		return f.reply(2), nil
	}
	access, err = grant(ctx, admit)
	require.NoError(t, err)
	require.Equal(t, f.reply(2).Tokens.Access, access.Token)

	refused := errors.New("limit")
	access, err = grant(ctx, func() error { return refused })
	require.ErrorIs(t, err, refused)
	require.Empty(t, access)
	require.NoError(t, f.Logout(ctx))

	again := f.connect(t, f.reply(3))
	require.Equal(t, id.Reference, again.Reference)

	access, err = grant(ctx, admit)
	require.ErrorIs(t, err, ErrAccountChanged)
	require.Empty(t, access)
	require.Equal(t, 2, count)
}

func TestFailedRenewalDoesNotReserve(t *testing.T) {
	f := newAccountFixture(t)
	first := f.reply(1)
	id := f.connect(t, first)
	grant, err := f.Grant(t.Context(), id.Reference)
	require.NoError(t, err)

	f.clock = first.Tokens.ExpiresAt
	f.call = nil
	access, err := grant(t.Context(), func() error {
		t.Error("reserved")

		return nil
	})
	require.ErrorIs(t, err, ErrNotSent)
	require.Empty(t, access)
}

func TestGrantReadsReplacementBeforeAdmission(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	id := f.connect(t, f.reply(1))
	grant, err := f.Grant(ctx, id.Reference)
	require.NoError(t, err)

	read := make(chan struct{}, 1)
	f.now = func() time.Time {
		select {
		case read <- struct{}{}:
		default:
		}

		return f.clock
	}
	r, err := f.load(ctx)
	require.NoError(t, err)

	r.Tokens = f.reply(2).Tokens
	got := make(chan string, 1)

	f.mu.Lock()
	go func() {
		token, _ := grant(ctx, func() error { return nil })
		got <- token.Token
	}()

	select {
	case <-read:
		err = f.save(ctx, &r)
	case <-time.After(3 * time.Second):
		t.Error("access did not reach the clock")
	}
	f.mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, r.Tokens.Access, <-got)
}

func TestGrantRejectionMatchesOnlyIssuedToken(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	id := f.connect(t, f.reply(1))
	grant, err := f.Grant(ctx, id.Reference)
	require.NoError(t, err)
	first, err := grant(ctx, func() error { return nil })
	require.NoError(t, err)
	r, err := f.load(ctx)
	require.NoError(t, err)

	r.Tokens = f.reply(2).Tokens
	require.NoError(t, f.save(ctx, &r))
	require.NoError(t, first.Rejected(ctx))
	second, err := grant(ctx, func() error { return nil })
	require.NoError(t, err)
	require.Equal(t, r.Tokens.Access, second.Token)
	require.NoError(t, second.Rejected(ctx))
	r, err = f.load(ctx)
	require.NoError(t, err)
	require.Equal(t, Reconnect, r.State)
	require.Empty(t, r.Tokens)
	require.Equal(t, id.Reference, r.Registration.Reference)

	_, err = grant(ctx, func() error {
		t.Error("reserved")

		return nil
	})
	require.ErrorIs(t, err, ErrReconnect)
}
