package codex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type accountFixture struct {
	*Accounts
	db    string
	clock time.Time
}

func newAccountFixture(t *testing.T) *accountFixture {
	t.Helper()

	file := filepath.Join(t.TempDir(), "accounts.db")
	s, err := store.Open(t.Context(), file)
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close() })

	v, err := auth.NewVault(s, make([]byte, auth.MasterKeyLen))
	require.NoError(t, err)

	f := &accountFixture{Accounts: NewAccounts(v, nil), db: file, clock: time.Unix(1_750_000_000, 0).UTC()}
	f.now = func() time.Time { return f.clock }

	return f
}

func (f *accountFixture) reply(n int) AccountReply {
	suffix := strconv.Itoa(n)

	return AccountReply{
		Registration: Registration{ClientID: "issued-client", Subject: "verified-subject", Email: "test@example.org"},
		Tokens: Tokens{
			Access: "synthetic-access-" + suffix, Refresh: "synthetic-renewal-" + suffix, ID: "identity-token-" + suffix,
			Scope: "openid chatgpt.tokens.use.direct offline_access", ExpiresAt: f.clock.Add(time.Hour),
		},
	}
}

func (f *accountFixture) connect(t *testing.T, reply AccountReply) Registration {
	t.Helper()

	f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
		assert.Equal(t, ExchangeCode, req.Operation)

		return reply, nil
	}

	candidate, err := f.Enroll(t.Context(), Exchange{ClientID: reply.Registration.ClientID}, false)
	require.NoError(t, err)
	require.Empty(t, candidate.Tokens)
	require.NoError(t, f.Activate(t.Context(), candidate))

	return candidate.Registration
}

func (f *accountFixture) restart() *Accounts {
	restarted := NewAccounts(f.vault, f.call)
	restarted.now = f.now

	return restarted
}

func TestCancelledExchange(t *testing.T) {
	for _, mode := range []string{"granted", "not sent", "uncertain", "revoke failed"} {
		t.Run(mode, func(t *testing.T) {
			f := newAccountFixture(t)
			first := f.connect(t, f.reply(1))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			grant := f.reply(2)
			revoked := false
			f.call = func(bound context.Context, r AccountRequest) (AccountReply, error) {
				_, ok := bound.Deadline()
				require.True(t, ok)
				cancel()
				require.NoError(t, bound.Err())

				if r.Operation == Revoke {
					revoked = true

					require.Equal(t, grant.Tokens.Refresh, r.Tokens.Refresh)

					if mode == "revoke failed" {
						return AccountReply{}, ErrUnavailable
					}

					return AccountReply{}, nil
				}

				switch mode {
				case "not sent":
					return AccountReply{}, ErrNotSent
				case "uncertain":
					return AccountReply{}, errors.Join(ErrUnavailable, context.Canceled)
				}

				return grant, nil
			}
			candidate, err := f.Enroll(ctx, Exchange{ClientID: grant.Registration.ClientID}, true)
			require.Empty(t, candidate)

			if mode == "uncertain" || mode == "revoke failed" {
				require.ErrorIs(t, err, ErrUnusedGrant)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}

			assert.Equal(t, mode == "granted" || mode == "revoke failed", revoked)
			ref, err := f.Connection(t.Context())
			require.NoError(t, err)
			assert.Equal(t, first.Reference, ref)
		})
	}
}

func TestAccountLifecycle(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	host, err := f.HostID(ctx)
	require.NoError(t, err)
	require.Equal(t, uuid.Version(4), uuid.MustParse(host).Version())
	require.Equal(t, uuid.MustParse(host).URN(), host)

	first := f.reply(1)
	id := f.connect(t, first)
	restarted := f.restart()
	hostAgain, err := restarted.HostID(ctx)
	require.NoError(t, err)
	require.Equal(t, host, hostAgain)

	ref, err := restarted.Connection(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, ref)
	require.Equal(t, id.Reference, ref)

	status, err := restarted.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, Status{State: Connected, Label: first.Registration.Email}, status)
	unsafe := Registration{Email: "unsafe@example.org\x1b[2J"}
	require.NotEqual(t, unsafe.Email, unsafe.Label())

	mask, err := f.vault.Values(ctx)
	require.NoError(t, err)
	require.Subset(t, mask, []string{host, id.Email, id.Subject, id.ClientID, first.Tokens.Access, first.Tokens.Refresh, first.Tokens.ID})
	require.NotContains(t, mask, ref)
	require.NotContains(t, mask, first.Tokens.Scope)

	record, err := f.load(ctx)
	require.NoError(t, err)
	bundle, err := json.Marshal(record)
	require.NoError(t, err)
	require.Contains(t, mask, string(bundle))

	restarted.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
		assert.Equal(t, AccountRequest{Operation: ListModels, Tokens: Tokens{Access: first.Tokens.Access}}, req)

		return AccountReply{Models: []Model{{ID: "example-model"}}}, nil
	}

	models, err := restarted.Models(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, []Model{{ID: "example-model"}}, models)

	restarted.call = func(revokeCtx context.Context, req AccountRequest) (AccountReply, error) {
		_, bounded := revokeCtx.Deadline()
		assert.True(t, bounded)
		assert.Equal(t, Revoke, req.Operation)
		assert.Equal(t, first.Tokens.Refresh, req.Tokens.Refresh)

		current, err := f.Connection(ctx)
		require.NoError(t, err)
		assert.Empty(t, current)

		return AccountReply{}, errors.New(first.Tokens.Refresh)
	}
	err = restarted.Logout(ctx)
	require.ErrorIs(t, err, ErrUnavailable)
	require.ErrorIs(t, err, ErrRevocationIncomplete)

	record, err = f.load(ctx)
	require.NoError(t, err)
	require.Empty(t, record.Tokens)
	require.Equal(t, id, record.Registration)

	_, err = f.Access(ctx, ref)
	require.ErrorIs(t, err, ErrReconnect)
	again := f.connect(t, f.reply(2))
	require.Equal(t, id, again)
}

func TestAccountLateCatalogRejection(t *testing.T) {
	for _, change := range []string{"cancel", "rotate", "reconnect"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()

			caller, cancel := context.WithCancel(ctx)
			defer cancel()

			f := newAccountFixture(t)
			first := f.reply(1)
			id := f.connect(t, first)
			f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
				switch req.Operation {
				case Renew:
					return f.reply(2), nil
				case Revoke:
					return AccountReply{}, nil
				}

				require.Equal(t, ListModels, req.Operation)
				require.Equal(t, first.Tokens.Access, req.Tokens.Access)

				switch change {
				case "cancel":
					cancel()
				case "rotate":
					f.clock = first.Tokens.ExpiresAt
					_, err := f.Access(ctx, id.Reference)
					require.NoError(t, err)
				case "reconnect":
					require.NoError(t, f.Logout(ctx))
					require.Equal(t, id, f.connect(t, first))
				}

				return AccountReply{}, ErrRejectedToken
			}

			_, err := f.Models(caller, id.Reference)
			require.ErrorIs(t, err, ErrReconnect)
			token, err := f.restart().Access(ctx, id.Reference)

			switch change {
			case "cancel":
				require.ErrorIs(t, err, ErrReconnect)
				assert.Empty(t, token)
			case "rotate":
				require.NoError(t, err)
				assert.Equal(t, f.reply(2).Tokens.Access, token)
			case "reconnect":
				require.NoError(t, err)
				assert.Equal(t, first.Tokens.Access, token)
			}
		})
	}
}

func TestAccountDeclinedAndReplacement(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	reply := f.reply(1)
	reply.Tokens.Scope = "openid chatgpt.tokens.use.direct.invalid"
	f.call = func(_ context.Context, _ AccountRequest) (AccountReply, error) { return reply, nil }
	ex := Exchange{ClientID: reply.Registration.ClientID}

	_, err := f.Enroll(ctx, ex, false)
	require.ErrorIs(t, err, ErrDeclined)
	state, err := f.restart().Status(ctx)
	require.NoError(t, err)
	require.Equal(t, Declined, state.State)

	id, err := f.Current(ctx)
	require.NoError(t, err)
	require.Equal(t, ex.ClientID, id.ClientID)
	_, err = f.Access(ctx, id.Reference)
	require.ErrorIs(t, err, ErrDeclined)
	require.Equal(t, id, f.connect(t, f.reply(2)))

	reply = f.reply(3)
	f.call = func(_ context.Context, _ AccountRequest) (AccountReply, error) { return reply, nil }
	reply.Registration.Subject = "other-subject"

	_, err = f.Enroll(ctx, ex, false)
	require.ErrorIs(t, err, ErrAccountChanged)

	reply.Registration.ClientID = "other-client"
	_, err = f.Enroll(ctx, ex, false)
	require.ErrorIs(t, err, ErrAccountChanged)

	ex.ClientID = reply.Registration.ClientID
	reply.Tokens.Refresh = ""
	_, err = f.Enroll(ctx, ex, true)
	require.ErrorIs(t, err, ErrDeclined)

	reply.Tokens = f.reply(3).Tokens

	next, err := f.Enroll(ctx, ex, true)
	require.NoError(t, err)
	tok, err := f.Access(ctx, id.Reference)
	require.NoError(t, err)
	require.Equal(t, f.reply(2).Tokens.Access, tok)
	require.NoError(t, f.Activate(ctx, next))
	require.ErrorIs(t, f.Activate(ctx, next), ErrAccountChanged)

	_, err = f.Access(ctx, id.Reference)
	require.ErrorIs(t, err, ErrAccountChanged)
	tok, err = f.Access(ctx, next.Registration.Reference)
	require.NoError(t, err)
	require.Equal(t, reply.Tokens.Access, tok)
}

func TestAccountConcurrentRenewal(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	first := f.reply(1)
	first.Tokens.EarliestRefreshAt = first.Tokens.ExpiresAt.Add(-time.Second)
	id := f.connect(t, first)

	var rotations atomic.Int32

	arrived := make(chan struct{})
	resume := make(chan struct{})
	f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
		assert.Equal(t, Renew, req.Operation)
		assert.Equal(t, id, req.Registration)

		n := int(rotations.Add(1))
		assert.Equal(t, f.reply(n).Tokens.Refresh, req.Tokens.Refresh)

		if n == 1 {
			close(arrived)
			<-resume
		}

		return f.reply(n + 1), nil
	}

	f.clock = first.Tokens.ExpiresAt.Add(-time.Minute)
	token, err := f.Access(ctx, id.Reference)
	require.NoError(t, err)
	require.Equal(t, first.Tokens.Access, token)
	require.Zero(t, rotations.Load())

	f.clock = first.Tokens.ExpiresAt
	results := make(chan string, 3)

	for range 3 {
		go func() {
			tok, err := f.Access(ctx, id.Reference)
			assert.NoError(t, err)

			results <- tok
		}()
	}

	<-arrived

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	_, err = f.Access(cancelCtx, id.Reference)

	close(resume)
	require.ErrorIs(t, err, context.Canceled)

	for range 3 {
		require.Equal(t, f.reply(2).Tokens.Access, <-results)
	}

	require.Equal(t, int32(1), rotations.Load())

	for n := 3; n <= 6; n++ {
		f.clock = f.clock.Add(time.Hour)
		token, err = f.restart().Access(ctx, id.Reference)
		require.NoError(t, err)
		require.Equal(t, f.reply(n).Tokens.Access, token)
	}

	require.Equal(t, int32(5), rotations.Load())
}

func TestAccountInterruptedRotation(t *testing.T) {
	for _, failure := range []string{"transport", "persistence", "cancellation"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountFixture(t)
			first := f.reply(1)
			id := f.connect(t, first)
			f.clock = first.Tokens.ExpiresAt.Add(-time.Second)

			requestCtx, cancel := context.WithCancel(ctx)
			defer cancel()

			calls := 0
			f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
				if req.Operation == Revoke {
					require.Equal(t, f.reply(2).Tokens.Refresh, req.Tokens.Refresh)

					return AccountReply{}, nil
				}

				calls++

				switch failure {
				case "persistence":
					db, err := sql.Open("sqlite", f.db)
					require.NoError(t, err)

					defer db.Close()

					_, err = db.ExecContext(ctx, "CREATE TRIGGER fail_update BEFORE UPDATE ON secrets BEGIN SELECT RAISE(ABORT,'broken'); END")
					require.NoError(t, err)

					return f.reply(2), nil
				case "cancellation":
					cancel()

					return AccountReply{}, context.Canceled
				default:
					return AccountReply{}, errors.New(first.Tokens.Refresh)
				}
			}

			token, err := f.Access(requestCtx, id.Reference)
			require.Error(t, err)
			require.Empty(t, token)
			require.NotContains(t, err.Error(), first.Tokens.Refresh)

			restarted := f.restart()
			token, err = restarted.Access(ctx, id.Reference)
			require.NoError(t, err)
			require.Equal(t, first.Tokens.Access, token)

			f.clock = first.Tokens.ExpiresAt
			token, err = restarted.Access(ctx, id.Reference)
			require.ErrorIs(t, err, ErrReconnect)
			require.Empty(t, token)

			ref, err := restarted.Connection(ctx)
			require.NoError(t, err)
			require.Empty(t, ref)
			require.Equal(t, 1, calls)
		})
	}
}

func TestAccountLogoutInvalidatesPendingReplies(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	first := f.reply(1)
	id := f.connect(t, first)
	f.clock = first.Tokens.ExpiresAt
	f.call = func(_ context.Context, _ AccountRequest) (AccountReply, error) { return f.reply(3), nil }
	pending, err := f.Enroll(ctx, Exchange{ClientID: id.ClientID}, false)
	require.NoError(t, err)

	var revoked []string

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
		if req.Operation == Renew {
			close(started)
			<-release

			return f.reply(2), nil
		}

		assert.Equal(t, Revoke, req.Operation)
		revoked = append(revoked, req.Tokens.Refresh)

		return AccountReply{}, nil
	}

	go func() {
		token, err := f.Access(ctx, id.Reference)
		assert.Empty(t, token)

		done <- err
	}()

	<-started

	err = f.Logout(ctx)

	close(release)
	require.NoError(t, err)
	require.ErrorIs(t, <-done, ErrAccountChanged)
	require.ErrorIs(t, f.Activate(ctx, pending), ErrAccountChanged)
	require.Equal(t, []string{first.Tokens.Refresh, f.reply(2).Tokens.Refresh, f.reply(3).Tokens.Refresh}, revoked)

	after, err := f.restart().load(ctx)
	require.NoError(t, err)
	require.Empty(t, after.Tokens)
	require.Equal(t, Disconnected, after.State)
}

func TestAccountRenewalBeforeAndAfterSending(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	first := f.reply(1)
	id := f.connect(t, first)
	f.clock = first.Tokens.ExpiresAt

	f.call = func(_ context.Context, _ AccountRequest) (AccountReply, error) {
		return AccountReply{}, errors.Join(ErrNotSent, context.Canceled, errors.New(first.Tokens.Refresh))
	}

	token, err := f.Access(ctx, id.Reference)
	require.Empty(t, token)
	require.ErrorIs(t, err, ErrNotSent)
	require.NotContains(t, err.Error(), first.Tokens.Refresh)

	caller, cancel := context.WithCancel(ctx)
	defer cancel()

	f.call = func(shared context.Context, req AccountRequest) (AccountReply, error) {
		require.Equal(t, Renew, req.Operation)
		require.Equal(t, first.Tokens.Refresh, req.Tokens.Refresh)
		cancel()

		_, bounded := shared.Deadline()
		require.True(t, bounded)
		require.NoError(t, shared.Err())

		return f.reply(2), nil
	}

	token, err = f.restart().Access(caller, id.Reference)
	require.Empty(t, token)
	require.ErrorIs(t, err, context.Canceled)

	f.call = nil
	token, err = f.restart().Access(ctx, id.Reference)
	require.NoError(t, err)
	require.Equal(t, f.reply(2).Tokens.Access, token)
}

func TestAccountRejectedRenewal(t *testing.T) {
	for _, failure := range []error{ErrReconnect, ErrInvalidClient} {
		f := newAccountFixture(t)
		first := f.reply(1)
		id := f.connect(t, first)
		f.clock = first.Tokens.ExpiresAt

		calls := 0
		f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
			calls++

			require.Equal(t, Renew, req.Operation)

			return AccountReply{}, errors.Join(failure, errors.New(first.Tokens.Refresh))
		}

		token, err := f.Access(t.Context(), id.Reference)
		require.Empty(t, token)
		require.Equal(t, failure, err)

		r, err := f.restart().load(t.Context())
		require.NoError(t, err)
		require.Equal(t, Reconnect, r.State)
		require.False(t, r.Rotating)
		require.Equal(t, id, r.Registration)

		if failure == ErrInvalidClient {
			require.Equal(t, first.Tokens, r.Tokens)
		} else {
			require.Empty(t, r.Tokens)
		}

		_, err = f.restart().Access(t.Context(), id.Reference)
		require.ErrorIs(t, err, failure)
		_, err = f.restart().Grant(t.Context(), id.Reference)
		require.ErrorIs(t, err, failure)
		status, err := f.restart().Status(t.Context())
		require.NoError(t, err)
		require.Equal(t, failure == ErrInvalidClient, status.InvalidClient)
		require.Equal(t, 1, calls)
	}
}

func TestAccountPendingIdentity(t *testing.T) {
	for _, valid := range []bool{true, false} {
		t.Run(strconv.FormatBool(valid), func(t *testing.T) {
			ctx := t.Context()
			f := newAccountFixture(t)
			first := f.reply(1)
			id := f.connect(t, first)
			f.clock = first.Tokens.ExpiresAt
			next := f.reply(2)

			var calls []string

			f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
				calls = append(calls, req.Operation)
				switch req.Operation {
				case Renew:
					require.Equal(t, first.Tokens.Refresh, req.Tokens.Refresh)

					return next, ErrPendingIdentity
				case VerifyPending:
					require.Equal(t, id, req.Registration)
					require.Equal(t, next.Tokens, req.Tokens)

					if len(calls) == 2 {
						return next, ErrPendingIdentity
					}

					if !valid {
						return AccountReply{}, ErrAccountChanged
					}

					return next, nil
				case Revoke:
					require.Equal(t, next.Tokens.Refresh, req.Tokens.Refresh)

					return AccountReply{}, nil
				default:
					t.Fatal(req.Operation)

					return AccountReply{}, nil
				}
			}

			for range 2 {
				token, err := f.restart().Access(ctx, id.Reference)
				require.ErrorIs(t, err, ErrPendingIdentity)
				require.Empty(t, token)
			}

			token, err := f.restart().Access(ctx, id.Reference)
			if valid {
				require.NoError(t, err)
				require.Equal(t, next.Tokens.Access, token)

				token, err = f.restart().Access(ctx, id.Reference)
				require.NoError(t, err)
				require.Equal(t, next.Tokens.Access, token)
				require.Equal(t, []string{Renew, VerifyPending, VerifyPending}, calls)
			} else {
				require.ErrorIs(t, err, ErrAccountChanged)
				require.Empty(t, token)
				require.Equal(t, []string{Renew, VerifyPending, VerifyPending, Revoke}, calls)

				_, err = f.restart().Access(ctx, id.Reference)
				require.ErrorIs(t, err, ErrReconnect)
			}
		})
	}
}

func TestAccountDroppedGrants(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	first := f.reply(1)
	id := f.connect(t, first)
	reply := f.reply(2)
	reply.Registration.ClientID = "another-client"
	ex := Exchange{ClientID: reply.Registration.ClientID}

	var revoked []string

	f.call = func(cleanup context.Context, req AccountRequest) (AccountReply, error) {
		if req.Operation == ExchangeCode {
			return reply, nil
		}

		require.Equal(t, Revoke, req.Operation)
		require.NoError(t, cleanup.Err())
		_, bounded := cleanup.Deadline()
		require.True(t, bounded)

		revoked = append(revoked, req.Tokens.Refresh)

		return AccountReply{}, nil
	}

	pending, err := f.Enroll(ctx, ex, true)
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, f.Discard(canceled, pending))
	require.ErrorIs(t, f.Activate(ctx, pending), ErrAccountChanged)
	require.Equal(t, []string{reply.Tokens.Refresh}, revoked)

	reply.Tokens = first.Tokens
	pending, err = f.Enroll(ctx, ex, true)
	require.NoError(t, err)
	require.NoError(t, f.Discard(ctx, pending))
	require.Len(t, revoked, 1)

	reply.Tokens = f.reply(3).Tokens
	pending, err = f.Enroll(ctx, ex, true)
	require.NoError(t, err)
	require.NoError(t, f.Activate(ctx, pending))
	require.NoError(t, f.Discard(ctx, pending))
	require.Equal(t, []string{f.reply(2).Tokens.Refresh, first.Tokens.Refresh}, revoked)

	active, err := f.Connection(ctx)
	require.NoError(t, err)
	require.NotEqual(t, id.Reference, active)
	require.Equal(t, pending.Registration.Reference, active)
}

func TestAccountDecliningReplacementPreservesRegistration(t *testing.T) {
	for _, state := range []string{Disconnected, Reconnect} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountFixture(t)
			first := f.reply(1)
			id := f.connect(t, first)
			f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
				if req.Operation == Renew {
					return AccountReply{}, ErrReconnect
				}

				return AccountReply{}, nil
			}

			if state == Disconnected {
				require.NoError(t, f.Logout(ctx))
			} else {
				f.clock = first.Tokens.ExpiresAt
				_, err := f.Access(ctx, id.Reference)
				require.ErrorIs(t, err, ErrReconnect)
			}

			reply := f.reply(2)
			reply.Registration.ClientID = "declined-client"
			reply.Tokens.Scope = "openid"

			var revoked string

			f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
				if req.Operation == Revoke {
					revoked = req.Tokens.Refresh

					return AccountReply{}, nil
				}

				return reply, nil
			}

			_, err := f.Enroll(ctx, Exchange{ClientID: reply.Registration.ClientID}, true)
			require.ErrorIs(t, err, ErrDeclined)
			require.Equal(t, reply.Tokens.Refresh, revoked)

			record, err := f.restart().load(ctx)
			require.NoError(t, err)
			require.Equal(t, state, record.State)
			require.Equal(t, id, record.Registration)
		})
	}
}

func TestAccountShutdownWaitsForRotation(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	first := f.reply(1)
	id := f.connect(t, first)
	f.clock = first.Tokens.ExpiresAt
	started, release := make(chan struct{}), make(chan struct{})
	f.call = func(_ context.Context, _ AccountRequest) (AccountReply, error) {
		close(started)
		<-release

		return f.reply(2), nil
	}

	done := make(chan error, 1)

	go func() {
		_, err := f.Access(ctx, id.Reference)
		done <- err
	}()

	<-started

	shutdown := make(chan struct{})

	go func() {
		f.Shutdown()
		close(shutdown)
	}()

	assert.Eventually(t, f.closed.Load, time.Second, time.Millisecond)

	select {
	case <-shutdown:
		t.Error("closed during renewal")
	default:
	}

	close(release)
	<-shutdown

	require.NoError(t, <-done)

	_, err := f.Access(ctx, id.Reference)
	require.ErrorIs(t, err, context.Canceled)
	token, err := f.restart().Access(ctx, id.Reference)
	require.NoError(t, err)
	require.Equal(t, f.reply(2).Tokens.Access, token)
}

func TestDelayedVerificationRenewsOnlyTheReplacement(t *testing.T) {
	ctx := t.Context()
	f := newAccountFixture(t)
	first := f.reply(1)
	id := f.connect(t, first)
	f.clock = first.Tokens.ExpiresAt
	next := f.reply(2)
	f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
		require.Equal(t, Renew, req.Operation)

		return next, ErrPendingIdentity
	}
	_, err := f.Access(ctx, id.Reference)
	require.ErrorIs(t, err, ErrPendingIdentity)

	f.clock = next.Tokens.ExpiresAt
	f.call = func(_ context.Context, req AccountRequest) (AccountReply, error) {
		require.Equal(t, next.Tokens.Refresh, req.Tokens.Refresh)

		if req.Operation == VerifyPending {
			return next, nil
		}

		require.Equal(t, Renew, req.Operation)

		return f.reply(3), nil
	}
	token, err := f.restart().Access(ctx, id.Reference)
	require.NoError(t, err)
	require.Equal(t, f.reply(3).Tokens.Access, token)
}

func TestCancelLogoutClearsLocalTokens(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f := newAccountFixture(t)
	f.connect(t, f.reply(1))
	f.call = func(callCtx context.Context, req AccountRequest) (AccountReply, error) {
		require.Equal(t, Revoke, req.Operation)
		cancel()
		require.ErrorIs(t, callCtx.Err(), context.Canceled)

		return AccountReply{}, callCtx.Err()
	}
	require.ErrorIs(t, f.Logout(ctx), ErrRevocationIncomplete)
	stored, err := f.load(t.Context())
	require.NoError(t, err)
	require.Empty(t, stored.Tokens)
	require.Equal(t, Disconnected, stored.State)
}
