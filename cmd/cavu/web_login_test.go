package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/api"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testWebAccounts(t *testing.T, helper codex.AccountCall) *webAccounts {
	t.Helper()

	ctx := t.Context()
	a, err := openApp(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(a.close)
	require.NoError(t, a.lock(roleServe))

	for _, session := range []string{"owner", "other"} {
		require.NoError(t, a.store.CreateSession(ctx, session, time.Now(), time.Now().Add(time.Hour)))
	}

	rt := authRuntime{fakeRuntime: &fakeRuntime{labels: sandbox.ImageLabels{
		CavuVersion: version, AgentVersion: claudecode.Version, CodexVersion: codex.Version,
	}, found: true}, helper: helper}
	previous := detectRuntime
	detectRuntime = func(context.Context, string, *forge.Client) (containerRuntime, error) { return rt, nil }

	w := &webAccounts{app: a}

	t.Cleanup(func() {
		if done := w.stop(); done != nil {
			select {
			case <-done:
			case <-time.After(within):
				t.Error("account operation still running")
			}
		}

		detectRuntime = previous
	})

	return w
}

func webAction(t *testing.T, w *webAccounts, action, id string) api.ChatGPTStatus {
	t.Helper()

	s, err := w.Account(t.Context(), "owner", api.ChatGPTAction{Action: action, Attempt: id})
	require.NoError(t, err)
	b, err := json.Marshal(s)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "secret-")

	return s
}

func webCallback(t *testing.T, s api.ChatGPTStatus, clientID, code string) {
	t.Helper()

	require.NotNil(t, s.Attempt)
	require.NotEmpty(t, s.Attempt.ID)
	require.True(t, s.Attempt.ExpiresAt.After(time.Now()))
	address, err := url.Parse(s.Attempt.URL)
	require.NoError(t, err)

	q := address.Query()
	assert.False(t, q.Has("id_token_hint"))
	assert.NotEmpty(t, q.Get("ext_agent_host_id"))
	redirect, err := url.Parse(q.Get("redirect_uri"))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", redirect.Hostname())

	params := url.Values{"state": {q.Get("state")}, "client_id": {clientID}, "code": {code}}
	if !q.Has("agent_name_hint") {
		require.Equal(t, clientID, q.Get("client_id"))
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirect.String()+"?"+params.Encode(), nil)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusOK, res.StatusCode)
}

func webResult(t *testing.T, w *webAccounts) api.ChatGPTStatus {
	t.Helper()

	require.Eventually(t, func() bool {
		s := w.status(t.Context(), "owner")

		return s.Attempt == nil || s.Attempt.Candidate != ""
	}, within, time.Millisecond)

	return webAction(t, w, "", "")
}

func webGrant(id string) codex.AccountReply {
	return codex.AccountReply{
		Registration: codex.Registration{ClientID: id, Email: id + "@example.org", Subject: "secret-subject-" + id},
		Tokens: codex.Tokens{
			Access: "secret-access", Refresh: "secret-refresh-" + id, ID: "secret-id",
			Scope: "chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(time.Hour),
		},
	}
}

func TestWebAccountLifecycle(t *testing.T) {
	revoked := make(chan string, 8)
	w := testWebAccounts(t, func(_ context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		switch req.Operation {
		case codex.ExchangeCode:
			res := webGrant(req.Exchange.ClientID)
			switch req.Exchange.Code {
			case "deny":
				res.Tokens.Scope = ""
			case "wrong":
				res.Registration.Subject = "other"
			case "outage":
				return codex.AccountReply{}, errors.New("secret-failure")
			}

			return res, nil
		case codex.Revoke:
			revoked <- req.Tokens.Refresh

			return codex.AccountReply{}, nil
		case codex.ListModels:
			assert.Equal(t, "secret-access", req.Tokens.Access)

			return codex.AccountReply{Models: []codex.Model{{ID: "example", Name: "Example"}}}, nil
		}

		return codex.AccountReply{}, codex.ErrUnavailable
	})

	conflict := func(session, action, id string) {
		t.Helper()

		_, err := w.Account(t.Context(), session, api.ChatGPTAction{Action: action, Attempt: id})
		require.ErrorIs(t, err, api.ErrAccountConflict)
	}
	checkRevoked := func(id string) {
		t.Helper()

		select {
		case token := <-revoked:
			require.Equal(t, "secret-refresh-"+id, token)
		case <-time.After(within):
			t.Fatal("grant still live")
		}
	}

	first := webAction(t, w, "login", "")
	require.NotNil(t, first.Attempt)
	assert.Equal(t, codex.Disconnected, first.State)
	assert.False(t, first.Registered)
	assert.Nil(t, w.status(t.Context(), "other").Attempt)
	conflict("owner", "login", "")
	conflict("owner", "confirm", first.Attempt.ID)
	conflict("other", "cancel", first.Attempt.ID)
	webCallback(t, first, "one", "deny")
	denied := webResult(t, w)
	assert.Equal(t, codex.Declined, denied.State)
	assert.NotEmpty(t, denied.Error)
	checkRevoked("one")

	webCallback(t, webAction(t, w, "login", ""), "one", "correct")
	connected := webResult(t, w)
	assert.Equal(t, codex.Connected, connected.State)
	assert.Equal(t, "one@example.org", connected.Label)
	assert.True(t, connected.Registered)
	assert.Empty(t, connected.Error)
	assert.Nil(t, connected.Models)
	assert.Equal(t, []api.AccountModel{{ID: "example", Name: "Example"}}, webAction(t, w, "models", "").Models)
	assert.Nil(t, webAction(t, w, "", "").Models)

	webCallback(t, webAction(t, w, "login", ""), "one", "outage")
	assert.NotEmpty(t, webResult(t, w).Error)
	assert.Empty(t, w.status(t.Context(), "other").Error)
	webCallback(t, webAction(t, w, "login", ""), "one", "wrong")
	failed := webResult(t, w)
	assert.NotEmpty(t, failed.Error)
	assert.Equal(t, codex.Connected, failed.State)

	signedOut := webAction(t, w, "logout", "")
	assert.Equal(t, codex.Disconnected, signedOut.State)
	assert.True(t, signedOut.Registered)
	assert.Equal(t, "one@example.org", signedOut.Label)
	checkRevoked("one")

	webCallback(t, webAction(t, w, "switch", ""), "two", "correct")
	switching := webResult(t, w)
	require.NotNil(t, switching.Attempt)
	assert.Empty(t, switching.Attempt.URL)
	assert.Equal(t, "two@example.org", switching.Attempt.Candidate)
	assert.Nil(t, w.status(t.Context(), "other").Attempt)
	conflict("other", "confirm", switching.Attempt.ID)
	cancelled := webAction(t, w, "cancel", switching.Attempt.ID)
	assert.Nil(t, cancelled.Attempt)
	assert.Equal(t, "one@example.org", cancelled.Label)
	checkRevoked("two")

	webCallback(t, webAction(t, w, "login", ""), "one", "correct")
	assert.Equal(t, codex.Connected, webResult(t, w).State)
	webCallback(t, webAction(t, w, "switch", ""), "three", "correct")
	replacement := webResult(t, w)
	require.NotNil(t, replacement.Attempt)
	assert.Equal(t, "one@example.org", replacement.Label)
	conflict("owner", "cancel", switching.Attempt.ID)
	conflict("owner", "confirm", switching.Attempt.ID)
	replaced := webAction(t, w, "confirm", replacement.Attempt.ID)
	assert.Equal(t, "three@example.org", replaced.Label)
	assert.Equal(t, codex.Connected, replaced.State)
	checkRevoked("one")
	conflict("owner", "confirm", replacement.Attempt.ID)
}

func TestWebLoginLosesAuthorityDuringExchange(t *testing.T) {
	for _, end := range []string{"cancel", "session logout", "session removed", "shutdown"} {
		t.Run(end, func(t *testing.T) {
			started, release, discarded := make(chan struct{}), make(chan struct{}), make(chan struct{})
			w := testWebAccounts(t, func(ctx context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
				switch req.Operation {
				case codex.ExchangeCode:
					close(started)

					select {
					case <-ctx.Done():
						return codex.AccountReply{}, ctx.Err()
					case <-release:
					case <-time.After(within):
						return codex.AccountReply{}, codex.ErrUnavailable
					}

					if err := ctx.Err(); err != nil {
						return codex.AccountReply{}, err
					}

					return webGrant("one"), nil
				case codex.Revoke:
					close(discarded)
				}

				return codex.AccountReply{}, nil
			})
			begin := webAction(t, w, "login", "")
			webCallback(t, begin, "one", "correct")

			select {
			case <-started:
			case <-time.After(within):
				t.Fatal("no exchange")
			}

			poll := webAction(t, w, "", "")
			require.NotNil(t, poll.Attempt)
			assert.Empty(t, poll.Attempt.URL)
			assert.Empty(t, poll.Attempt.Candidate)
			assert.Equal(t, begin.Attempt.ID, poll.Attempt.ID)

			cancelled := make(chan error, 1)

			switch end {
			case "cancel":
				go func() {
					_, err := w.Account(t.Context(), "owner", api.ChatGPTAction{Action: "cancel", Attempt: poll.Attempt.ID})
					cancelled <- err
				}()

				// The cancel action waits for the exchange and discard to finish.
				require.Eventually(t, func() bool {
					w.mu.Lock()
					defer w.mu.Unlock()

					return w.active != nil && w.active.decided
				}, within, time.Millisecond)
			case "session logout":
				w.EndSession("owner")
			case "session removed":
				require.NoError(t, w.app.store.DeleteSessions(t.Context(), time.Time{}))
			case "shutdown":
				require.NotNil(t, w.stop())
			}

			close(release)

			if end == "cancel" {
				select {
				case err := <-cancelled:
					require.NoError(t, err)
				case <-time.After(within):
					t.Fatal("cancel still waiting")
				}
			}

			select {
			case <-discarded:
			case <-time.After(within):
				t.Fatal("candidate not discarded")
			}

			assert.Equal(t, codex.Disconnected, webResult(t, w).State)
		})
	}
}

func TestWebLoginExpiresWithSession(t *testing.T) {
	w := testWebAccounts(t, nil)
	expiry := time.Now().Add(500 * time.Millisecond)
	require.NoError(t, w.app.store.ExtendSession(t.Context(), "owner", expiry))
	login := webAction(t, w, "login", "")
	require.NotNil(t, login.Attempt)
	assert.Equal(t, expiry.UnixMilli(), login.Attempt.ExpiresAt.UnixMilli())
	expired := webResult(t, w)
	assert.Nil(t, expired.Attempt)
	assert.NotEmpty(t, expired.Error)
	assert.Equal(t, codex.Disconnected, expired.State)
}

func TestWebSwitchLosesSessionDuringExchange(t *testing.T) {
	var w *webAccounts

	revoked := make(chan string, 1)
	w = testWebAccounts(t, func(ctx context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		if req.Operation == codex.ExchangeCode {
			if req.Exchange.ClientID == "two" {
				if err := w.app.store.DeleteSessions(ctx, time.Time{}); err != nil {
					return codex.AccountReply{}, err
				}
			}

			return webGrant(req.Exchange.ClientID), nil
		}

		revoked <- req.Tokens.Refresh

		return codex.AccountReply{}, nil
	})
	webCallback(t, webAction(t, w, "login", ""), "one", "correct")
	require.Equal(t, codex.Connected, webResult(t, w).State)
	webCallback(t, webAction(t, w, "switch", ""), "two", "correct")

	select {
	case token := <-revoked:
		assert.Equal(t, "secret-refresh-two", token)
	case <-time.After(within):
		t.Fatal("candidate still waiting for confirmation")
	}

	result := webResult(t, w)
	assert.Nil(t, result.Attempt)
	assert.Equal(t, "one@example.org", result.Label)
}

func TestWebSwitchExpiresBeforeConfirmation(t *testing.T) {
	revoked := make(chan string, 1)
	w := testWebAccounts(t, func(_ context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		if req.Operation == codex.ExchangeCode {
			return webGrant(req.Exchange.ClientID), nil
		}

		assert.Equal(t, codex.Revoke, req.Operation)

		revoked <- req.Tokens.Refresh

		return codex.AccountReply{}, nil
	})
	webCallback(t, webAction(t, w, "login", ""), "one", "correct")
	require.Equal(t, codex.Connected, webResult(t, w).State)
	require.NoError(t, w.app.store.ExtendSession(t.Context(), "owner", time.Now().Add(time.Second)))
	webCallback(t, webAction(t, w, "switch", ""), "two", "correct")
	switching := webResult(t, w)
	require.NotNil(t, switching.Attempt)
	require.Equal(t, "two@example.org", switching.Attempt.Candidate)

	select {
	case token := <-revoked:
		assert.Equal(t, "secret-refresh-two", token)
	case <-time.After(within):
		t.Fatal("expired grant still live")
	}

	result := webResult(t, w)
	assert.Nil(t, result.Attempt)
	assert.Equal(t, codex.Connected, result.State)
	assert.Equal(t, "one@example.org", result.Label)
}

func TestWebLogoutFinishesAfterBrowserLeaves(t *testing.T) {
	for _, end := range []string{"request cancelled", "session logout"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var (
				w               *webAccounts
				revokeAttempted bool
				revokeErr       error
			)

			w = testWebAccounts(t, func(revoke context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
				if req.Operation == codex.ExchangeCode {
					return webGrant(req.Exchange.ClientID), nil
				}

				assert.Equal(t, codex.Revoke, req.Operation)
				assert.Equal(t, "secret-refresh-one", req.Tokens.Refresh)

				if end == "request cancelled" {
					cancel()
				} else {
					w.EndSession("owner")
				}

				_, bounded := revoke.Deadline()
				assert.True(t, bounded)

				revokeAttempted, revokeErr = true, revoke.Err()

				if end == "session logout" {
					return codex.AccountReply{}, nil
				}

				return codex.AccountReply{}, errors.New("secret-failure")
			})
			webCallback(t, webAction(t, w, "login", ""), "one", "correct")
			require.Equal(t, codex.Connected, webResult(t, w).State)
			_, err := w.Account(ctx, "owner", api.ChatGPTAction{Action: "logout"})
			require.NoError(t, err)
			require.True(t, revokeAttempted)
			require.NoError(t, revokeErr)
			status := webAction(t, w, "", "")
			assert.Equal(t, codex.Disconnected, status.State)

			if end == "request cancelled" {
				assert.NotEmpty(t, status.Error)
			} else {
				assert.Empty(t, status.Error)
			}

			assert.Empty(t, w.status(t.Context(), "other").Error)
		})
	}
}

func TestWebLoginInvalidClientAndRevocationFailure(t *testing.T) {
	w := testWebAccounts(t, func(_ context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		switch req.Operation {
		case codex.ExchangeCode:
			grant := webGrant("one")
			grant.Tokens.ExpiresAt = time.Now().Add(30 * time.Second)

			return grant, nil
		case codex.Renew:
			return codex.AccountReply{}, errors.Join(codex.ErrInvalidClient, errors.New("secret-failure"))
		}

		return codex.AccountReply{}, errors.New("secret-failure")
	})

	webCallback(t, webAction(t, w, "login", ""), "one", "correct")
	require.Equal(t, codex.Connected, webResult(t, w).State)
	failed := webAction(t, w, "models", "")
	assert.Empty(t, failed.Models)
	assert.Equal(t, codex.Reconnect, failed.State)
	assert.NotEmpty(t, failed.Error)
	assert.NotEmpty(t, webAction(t, w, "", "").Error)
	disconnected := webAction(t, w, "logout", "")
	assert.Equal(t, codex.Disconnected, disconnected.State)
	assert.NotEmpty(t, disconnected.Error)
}

func TestWebShutdownWaitsForPendingGrant(t *testing.T) {
	discarding, release := make(chan struct{}), make(chan struct{})
	w := testWebAccounts(t, func(ctx context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		if req.Operation == codex.ExchangeCode {
			return webGrant(req.Exchange.ClientID), nil
		}

		assert.Equal(t, codex.Revoke, req.Operation)
		assert.Equal(t, "secret-refresh-two", req.Tokens.Refresh)
		close(discarding)

		select {
		case <-release:
		case <-ctx.Done():
		}

		return codex.AccountReply{}, nil
	})
	webCallback(t, webAction(t, w, "login", ""), "one", "correct")
	require.Equal(t, codex.Connected, webResult(t, w).State)
	webCallback(t, webAction(t, w, "switch", ""), "two", "correct")
	require.NotNil(t, webResult(t, w).Attempt)
	done := w.stop()

	select {
	case <-discarding:
	case <-time.After(within):
		t.Fatal("pending grant still live")
	}

	select {
	case <-done:
		t.Fatal("operation ended during discard")
	default:
	}

	close(release)

	select {
	case <-done:
	case <-time.After(within):
		t.Fatal("operation still live")
	}

	assert.Equal(t, "one@example.org", webResult(t, w).Label)
}
