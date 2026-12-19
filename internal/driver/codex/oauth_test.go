package codex

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type oauthHandler func(*http.Request) (*http.Response, error)

func (h oauthHandler) RoundTrip(r *http.Request) (*http.Response, error) {
	return h(r)
}

func oauthResponse(status int, data string) *http.Response {
	return &http.Response{
		StatusCode: status, Body: io.NopCloser(strings.NewReader(data)),
		Header: http.Header{"Content-Type": {"application/json"}},
	}
}

const testDiscovery = `{"issuer":"https://auth.openai.com","jwks_uri":"https://auth.openai.com/.well-known/jwks.json",
	"revocation_endpoint":"https://auth.openai.com/api/accounts/oauth/revoke"}`

func exchangeRequest() AccountRequest {
	return AccountRequest{Operation: ExchangeCode, Exchange: Exchange{
		ClientID: "issued", Verifier: "verifier", Code: "exchange+&", Nonce: "nonce",
		RedirectURI: "http://127.0.0.1:1455/auth/callback",
	}}
}

func renewRequest() AccountRequest {
	return AccountRequest{
		Operation:    Renew,
		Tokens:       Tokens{Access: "old-access", Refresh: "old-refresh", ID: "old-id", Scope: "chatgpt.tokens.use.direct"},
		Registration: Registration{Reference: "ref", ClientID: "issued", Subject: "identity"},
	}
}

func testIdentity(t *testing.T, signer, published *rsa.PrivateKey, change jwt.MapClaims, grant string) oauthHandler {
	t.Helper()

	claims := jwt.MapClaims{
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "iss": oauthIssuer,
		"sub": "identity", "aud": "issued", "nonce": "nonce", "email": "name@example.com",
	}
	maps.Copy(claims, change)

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = "test"
	id, err := token.SignedString(signer)
	require.NoError(t, err)

	return func(r *http.Request) (*http.Response, error) {
		assert.Empty(t, r.Header.Get("Authorization"))

		switch r.URL.String() {
		case oauthRevoke:
			return oauthResponse(http.StatusOK, ""), nil
		case oauthDiscovery:
			assert.Equal(t, http.MethodGet, r.Method)

			return oauthResponse(http.StatusOK, testDiscovery), nil
		case oauthJWKS:
			assert.Equal(t, http.MethodGet, r.Method)

			modulus := base64.RawURLEncoding.EncodeToString(published.N.Bytes())

			return oauthResponse(http.StatusOK, `{"keys":[{"kty":"RSA","e":"AQAB","kid":"test","n":"`+modulus+`"}]}`), nil
		case oauthToken:
			assert.Equal(t, http.MethodPost, r.Method)
			require.NoError(t, r.ParseForm())

			if r.PostForm.Get("grant_type") == "authorization_code" {
				assert.Equal(t, url.Values{
					"grant_type": {"authorization_code"}, "client_id": {"issued"},
					"code_verifier": {"verifier"}, "code": {"exchange+&"},
					"redirect_uri": {"http://127.0.0.1:1455/auth/callback"}, "resource": {"https://api.openai.com/v1"},
				}, r.PostForm)
			}

			return oauthResponse(http.StatusOK, `{"token_type":"Bearer","access_token":"fresh","expires_in":3600,
				"earliest_refresh_at":1790036070,"id_token":"`+id+`",`+grant+`}`), nil
		default:
			t.Errorf("unexpected URL %q", r.URL)

			return nil, errors.New("unexpected destination")
		}
	}
}

func TestOAuthExchange(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	start := time.Now()

	const grant = `"scope":"email chatgpt.tokens.use.direct offline_access","refresh_token":"renewable"`

	reply, err := accountOperation(t.Context(), exchangeRequest(), testIdentity(t, key, key, nil, grant))
	require.NoError(t, err)
	require.Equal(t, Registration{ClientID: "issued", Subject: "identity", Email: "name@example.com"}, reply.Registration)
	require.True(t, PlanGranted(reply.Tokens))
	require.Equal(t, "renewable", reply.Tokens.Refresh)
	require.Equal(t, "fresh", reply.Tokens.Access)
	require.NotEmpty(t, reply.Tokens.ID)
	require.WithinRange(t, reply.Tokens.ExpiresAt, start.Add(time.Hour), time.Now().Add(time.Hour))
	require.Equal(t, int64(1790036070), reply.Tokens.EarliestRefreshAt.Unix())

	for _, disabled := range []string{
		`"scope":"email profile","refresh_token":"renewable"`,
		`"scope":"email chatgpt.tokens.use.directly","refresh_token":"renewable"`,
		`"scope":"chatgpt.tokens.use.direct"`,
	} {
		declined, err := accountOperation(t.Context(), exchangeRequest(), testIdentity(t, key, key, nil, disabled))
		require.NoError(t, err)
		require.Equal(t, reply.Registration, declined.Registration)
		require.NotEmpty(t, declined.Tokens.ID)
		require.False(t, PlanGranted(declined.Tokens))
	}
}

func TestOAuthRefusesInvalidIdentity(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	const grant = `"scope":"chatgpt.tokens.use.direct","refresh_token":"rotated"`

	for name, claims := range map[string]jwt.MapClaims{
		"issuer": {"iss": "https://untrusted.invalid"}, "audience": {"aud": "another"},
		"party": {"azp": "another"}, "ambiguous audience": {"aud": []string{"issued", "another"}},
		"expiry": {"exp": time.Now().Add(-time.Hour).Unix()}, "missing subject": {"sub": ""},
		"nonce": {"nonce": "other"}, "access hash": {"at_hash": "different"},
	} {
		t.Run(name, func(t *testing.T) {
			reply, err := accountOperation(t.Context(), exchangeRequest(), testIdentity(t, key, key, claims, grant))
			require.ErrorIs(t, err, ErrReconnect)
			require.Empty(t, reply)
		})
	}

	for _, req := range []AccountRequest{exchangeRequest(), renewRequest()} {
		reply, err := accountOperation(t.Context(), req, testIdentity(t, other, key, nil, grant))
		require.ErrorIs(t, err, ErrReconnect)
		require.Empty(t, reply)
	}

	prior := exchangeRequest()
	prior.Registration = renewRequest().Registration

	for _, req := range []AccountRequest{prior, renewRequest()} {
		reply, err := accountOperation(t.Context(), req, testIdentity(t, key, key, jwt.MapClaims{"sub": "switched"}, grant))
		require.ErrorIs(t, err, ErrAccountChanged)
		require.Empty(t, reply)
	}

	prior.Exchange.ClientID = "another"
	_, err = accountOperation(t.Context(), prior, nil)
	require.ErrorIs(t, err, ErrAccountChanged)

	prior.Exchange.ClientID = oauthDynamicClient
	_, err = accountOperation(t.Context(), prior, nil)
	require.ErrorIs(t, err, ErrReconnect)
}

func TestOAuthRenewal(t *testing.T) {
	req := renewRequest()
	transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, oauthToken, r.URL.String())
		require.Equal(t, http.MethodPost, r.Method)
		require.NoError(t, r.ParseForm())
		require.Equal(t, url.Values{
			"grant_type": {"refresh_token"}, "client_id": {"issued"},
			"refresh_token": {"old-refresh"}, "resource": {"https://api.openai.com/v1"},
		}, r.PostForm)

		return oauthResponse(http.StatusOK, `{"token_type":"bearer","expires_in":3600,"access_token":"next",
			"refresh_token":"rotated","earliest_refresh_at":"2026-09-19T12:00:00Z"}`), nil
	})
	reply, err := accountOperation(t.Context(), req, transport)
	require.NoError(t, err)
	require.Equal(t, req.Registration, reply.Registration)
	require.True(t, PlanGranted(reply.Tokens))
	require.Equal(t, "next", reply.Tokens.Access)
	require.Equal(t, "rotated", reply.Tokens.Refresh)
	require.Equal(t, req.Tokens.ID, reply.Tokens.ID)
	require.Equal(t, time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC), reply.Tokens.EarliestRefreshAt)
}

func TestOAuthPinsSignatureKeys(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	identity := testIdentity(t, key, key, nil, `"scope":"chatgpt.tokens.use.direct","refresh_token":"rotated"`)

	for _, discovery := range []string{
		strings.ReplaceAll(testDiscovery, oauthIssuer, "https://another.invalid"),
		strings.ReplaceAll(testDiscovery, oauthJWKS, oauthModels),
		strings.ReplaceAll(testDiscovery, oauthJWKS, "http://auth.openai.com/.well-known/jwks.json"),
		testDiscovery,
	} {
		transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case oauthDiscovery:
				return oauthResponse(200, discovery), nil
			case oauthToken:
				return identity(r)
			default:
				assert.JSONEq(t, testDiscovery, discovery)
				assert.Equal(t, oauthJWKS, r.URL.String())

				return oauthResponse(503, ""), nil
			}
		})

		reply, err := accountOperation(t.Context(), renewRequest(), transport)
		require.ErrorIs(t, err, ErrPendingIdentity)
		require.Equal(t, renewRequest().Registration, reply.Registration)
		require.Equal(t, "rotated", reply.Tokens.Refresh)
	}
}

func TestOAuthVerifiesRotationWithoutReusingRefresh(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	identity := testIdentity(t, key, key, nil, `"scope":"chatgpt.tokens.use.direct","refresh_token":"rotated"`)
	outage := oauthDiscovery
	rotations := 0

	transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == outage {
			return nil, errors.New("connection unavailable")
		}

		if r.URL.String() == oauthToken {
			rotations++
		}

		return identity(r)
	})

	pending, err := accountOperation(t.Context(), renewRequest(), transport)
	require.ErrorIs(t, err, ErrPendingIdentity)
	require.Equal(t, renewRequest().Registration, pending.Registration)
	require.Equal(t, "rotated", pending.Tokens.Refresh)
	require.Equal(t, "fresh", pending.Tokens.Access)
	require.NotEmpty(t, pending.Tokens.ID)

	req := AccountRequest{Operation: VerifyPending, Tokens: pending.Tokens, Registration: pending.Registration}
	outage = oauthJWKS
	retry, err := accountOperation(t.Context(), req, transport)
	require.ErrorIs(t, err, ErrPendingIdentity)
	require.Equal(t, pending, retry)

	outage = ""
	verified, err := accountOperation(t.Context(), req, transport)
	require.NoError(t, err)
	require.Equal(t, pending.Tokens, verified.Tokens)
	require.Equal(t, pending.Registration.Subject, verified.Registration.Subject)
	require.Equal(t, "name@example.com", verified.Registration.Email)

	req.Registration.Subject = "other"
	mismatch, err := accountOperation(t.Context(), req, transport)
	require.ErrorIs(t, err, ErrAccountChanged)
	require.Empty(t, mismatch)
	require.Equal(t, 1, rotations)
}

func TestOAuthRejectsIneligibleKeys(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	identity := testIdentity(t, key, key, nil, `"scope":"chatgpt.tokens.use.direct","refresh_token":"rotated"`)
	modulus := base64.RawURLEncoding.EncodeToString(key.N.Bytes())

	for _, meta := range []string{`"kid":"other"`, `"kid":"test","use":"enc"`, `"kid":"test","alg":"RS512"`} {
		transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == oauthJWKS {
				return oauthResponse(200, `{"keys":[{"kty":"RSA","e":"AQAB","n":"`+modulus+`",`+meta+`}]}`), nil
			}

			return identity(r)
		})
		reply, err := accountOperation(t.Context(), renewRequest(), transport)
		require.ErrorIs(t, err, ErrReconnect)
		require.Empty(t, reply)
	}
}

func TestOAuthUncertainRotation(t *testing.T) {
	for _, tc := range []struct {
		status   int
		response string
		want     error
	}{
		{400, `{"error":"invalid_grant","error_description":"unsafe"}`, ErrReconnect},
		{400, `{"error":"invalid_client","error_description":"unsafe"}`, ErrInvalidClient},
		{401, `{"error":{"code":"invalid_refresh_token"}}`, ErrReconnect},
		{400, `{"error":"token_expired"}`, ErrReconnect},
		{400, `{"error_reason":"refresh_token_expired"}`, ErrReconnect},
		{401, `{"error":{"code":"refresh_token_reused"}}`, ErrReconnect},
		{400, `{"error_reason":"refresh_token_invalidated"}`, ErrReconnect},
		{400, `{"error":"unrecognized"}`, ErrUnavailable},
		{500, `{"error":"invalid_grant"}`, ErrUnavailable},
		{503, `{"error":"invalid_client"}`, ErrUnavailable},
		{429, "", ErrRetryRenewal},
		{200, `{"token_type":"Bearer","access_token":"next","expires_in":3600,"refresh_token":"old-refresh"}`, ErrUnavailable},
		{200, `{"token_type":"Bearer","access_token":"next","expires_in":3600}`, ErrUnavailable},
		{200, `{"access_token":"secret"`, ErrUnavailable},
		{307, "", ErrUnavailable},
		{0, "", ErrUnavailable},
	} {
		calls := 0
		transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
			calls++

			if tc.status == 0 {
				_, err := io.Copy(io.Discard, r.Body)
				require.NoError(t, err)

				return nil, errors.New("unsafe transport details")
			}

			res := oauthResponse(tc.status, tc.response)
			res.Header.Set("Location", oauthRevoke)

			return res, nil
		})
		reply, err := accountOperation(t.Context(), renewRequest(), transport)
		require.Equal(t, tc.want, err)
		require.Empty(t, reply)
		require.Equal(t, 1, calls)
	}
}

func TestOAuthRenewalRetryAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		received bool
		status   int
		retry    bool
	}{
		{"before send", false, 0, true},
		{"throttled", true, 429, true},
		{"after send", true, 0, false},
		{"server error", true, 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountFixture(t)
			first := f.reply(1)
			id := f.connect(t, first)
			f.clock = first.Tokens.ExpiresAt
			calls := 0

			var late io.Reader

			f.call = func(ctx context.Context, req AccountRequest) (AccountReply, error) {
				require.Equal(t, Renew, req.Operation)
				require.Equal(t, first.Tokens.Refresh, req.Tokens.Refresh)

				calls++
				if calls > 1 {
					return f.reply(2), nil
				}

				return accountOperation(ctx, req, oauthHandler(func(r *http.Request) (*http.Response, error) {
					require.Nil(t, r.GetBody)

					if tc.received {
						require.NoError(t, r.ParseForm())
						require.Equal(t, first.Tokens.Refresh, r.PostForm.Get("refresh_token"))
					} else {
						late = r.Body
					}

					if tc.status == 0 {
						return nil, errors.New("transport failure")
					}

					return oauthResponse(tc.status, ""), nil
				}))
			}

			token, err := f.Access(ctx, id.Reference)
			require.ErrorIs(t, err, ErrUnavailable)
			require.Empty(t, token)
			require.Equal(t, 1, calls)

			if late != nil {
				data, err := io.ReadAll(late)
				require.ErrorIs(t, err, io.ErrClosedPipe)
				require.Empty(t, data)
			}

			restarted := f.restart()
			r, err := restarted.load(ctx)
			require.NoError(t, err)
			assert.Equal(t, !tc.retry, r.Rotating)
			assert.Equal(t, first.Tokens, r.Tokens)

			token, err = restarted.Access(ctx, id.Reference)
			if tc.retry {
				require.NoError(t, err)
				assert.Equal(t, f.reply(2).Tokens.Access, token)
				assert.Equal(t, 2, calls)
			} else {
				require.ErrorIs(t, err, ErrReconnect)
				assert.Empty(t, token)
				assert.Equal(t, 1, calls)
			}
		})
	}
}

func TestOAuthRevocation(t *testing.T) {
	req := renewRequest()
	req.Operation = Revoke

	for _, endpoint := range []string{oauthRevoke, "https://untrusted.invalid/revoke", oauthToken} {
		calls := 0
		transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
			calls++

			if r.URL.String() == oauthDiscovery {
				return oauthResponse(200, strings.ReplaceAll(testDiscovery, oauthRevoke, endpoint)), nil
			}

			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, oauthRevoke, r.URL.String())
			require.NoError(t, r.ParseForm())
			require.Equal(t, url.Values{"client_id": {"issued"}, "token": {"old-refresh"}, "token_type_hint": {"refresh_token"}}, r.PostForm)

			return oauthResponse(200, `{"revoked":true}`), nil
		})
		reply, err := accountOperation(t.Context(), req, transport)
		require.Empty(t, reply)

		if endpoint == oauthRevoke {
			require.NoError(t, err)
			require.Equal(t, 2, calls)
		} else {
			require.ErrorIs(t, err, ErrUnavailable)
			require.Equal(t, 1, calls)
		}
	}
}

func TestOAuthCatalog(t *testing.T) {
	req := AccountRequest{Operation: ListModels, Tokens: Tokens{Access: "access"}}
	data := `{"models":[{"slug":"b","display_name":"Beta","visibility":"list"},
		{"slug":"hidden","visibility":"hide"},{"slug":"a","display_name":"Alpha","visibility":"list"}]}`
	transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "https://api.openai.com/v1/models", r.URL.String())
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "Bearer access", r.Header.Get("Authorization"))

		return oauthResponse(http.StatusOK, data), nil
	})

	reply, err := accountOperation(t.Context(), req, transport)
	require.NoError(t, err)
	require.Equal(t, []Model{{ID: "b", Name: "Beta"}, {ID: "a", Name: "Alpha"}}, reply.Models)
	require.Empty(t, reply.Tokens)

	data += strings.Repeat(" ", 4<<20)
	_, err = accountOperation(t.Context(), req, transport)
	require.ErrorIs(t, err, ErrUnavailable)
}

func TestOAuthCatalogRejection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		err    error
		revoke bool
	}{
		{"revoked", 401, `{"error":{"code":"token_revoked"}}`, ErrReconnect, true},
		{"invalidated", 403, `{"error":{"code":"access_token_invalidated"}}`, ErrReconnect, true},
		{"expired", 401, `{"error":{"code":"token_expired"}}`, ErrReconnect, false},
		{"message only", 401, `{"error":{"message":"token_revoked"}}`, ErrReconnect, false},
		{"restricted", 403, `{"error":{"code":"subscription_sharing_user_not_eligible"}}`, ErrDeclined, false},
		{"outage", 503, `{"error":{"code":"token_revoked"}}`, ErrUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountFixture(t)
			first := f.reply(1)
			id := f.connect(t, first)
			f.call = func(ctx context.Context, req AccountRequest) (AccountReply, error) {
				require.Equal(t, ListModels, req.Operation)

				return accountOperation(ctx, req, oauthHandler(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, oauthModels, r.URL.String())
					require.Equal(t, "Bearer "+first.Tokens.Access, r.Header.Get("Authorization"))

					return oauthResponse(tc.status, tc.body), nil
				}))
			}

			list, err := f.Models(ctx, id.Reference)
			require.ErrorIs(t, err, tc.err)
			require.Empty(t, list)

			a := f.restart()
			r, err := a.load(ctx)
			require.NoError(t, err)
			assert.Equal(t, id, r.Registration)

			ref, err := a.Connection(ctx)
			require.NoError(t, err)

			if tc.revoke {
				assert.Empty(t, ref)
				assert.Equal(t, Reconnect, r.State)
				assert.Empty(t, r.Tokens)

				_, err = a.Grant(ctx, id.Reference)
				require.ErrorIs(t, err, ErrReconnect)
			} else {
				assert.Equal(t, id.Reference, ref)
				assert.Equal(t, first.Tokens, r.Tokens)
			}
		})
	}
}

func TestOAuthRetriesOnlyTransientRevocation(t *testing.T) {
	req := renewRequest()
	req.Operation = Revoke

	for _, first := range []int{503, 403} {
		attempts := 0
		transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == oauthDiscovery {
				return oauthResponse(200, testDiscovery), nil
			}

			attempts++
			if attempts == 1 {
				return oauthResponse(first, ""), nil
			}

			require.NoError(t, r.ParseForm())
			require.Equal(t, req.Tokens.Refresh, r.PostForm.Get("token"))

			return oauthResponse(200, ""), nil
		})

		_, err := accountOperation(t.Context(), req, transport)
		if first == 503 {
			require.NoError(t, err)
			require.Equal(t, 2, attempts)
		} else {
			require.ErrorIs(t, err, ErrUnavailable)
			require.Equal(t, 1, attempts)
		}
	}
}

func TestOAuthCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
		_, ok := r.Context().Deadline()
		require.True(t, ok)
		cancel()

		return nil, r.Context().Err()
	})
	reply, err := accountOperation(ctx, renewRequest(), transport)
	require.ErrorIs(t, err, ErrRetryRenewal)
	require.Empty(t, reply)
}

func TestOAuthRevokesRejectedGrant(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	identity := testIdentity(t, key, key, jwt.MapClaims{"sub": ""}, `"scope":"chatgpt.tokens.use.direct","refresh_token":"discarded"`)

	for _, req := range []AccountRequest{exchangeRequest(), renewRequest()} {
		calls := 0
		transport := oauthHandler(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == oauthRevoke {
				calls++

				require.NoError(t, r.ParseForm())
				require.Equal(t, "discarded", r.PostForm.Get("token"))
				require.Equal(t, "issued", r.PostForm.Get("client_id"))
			}

			return identity(r)
		})
		_, err := accountOperation(t.Context(), req, transport)
		require.ErrorIs(t, err, ErrReconnect)
		require.Equal(t, 1, calls)
	}
}

func TestOAuthChecksPendingIdentityAtReceipt(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	now := time.Now().UTC()
	identity := testIdentity(t, key, key, jwt.MapClaims{"iat": now.Add(-3 * time.Hour).Unix(), "exp": now.Add(-time.Hour).Unix()}, `"scope":"chatgpt.tokens.use.direct","refresh_token":"rotated"`)
	request, err := http.NewRequestWithContext(t.Context(), "POST", oauthToken, strings.NewReader("grant_type=refresh_token"))
	require.NoError(t, err)
	res, err := identity(request)
	require.NoError(t, err)

	defer res.Body.Close()

	var token struct {
		ID string `json:"id_token"`
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&token))

	req := renewRequest()
	req.Operation = VerifyPending
	req.Tokens.ID = token.ID
	req.Tokens.ReceivedAt = now.Add(-2 * time.Hour)
	_, err = accountOperation(t.Context(), req, identity)
	require.NoError(t, err)

	req.Tokens.ReceivedAt = now
	_, err = accountOperation(t.Context(), req, identity)
	require.ErrorIs(t, err, ErrReconnect)
}

func TestOAuthNullRefreshMetadata(t *testing.T) {
	req := renewRequest()
	reply, err := accountOperation(t.Context(), req, oauthHandler(func(*http.Request) (*http.Response, error) {
		return oauthResponse(http.StatusOK, `{"token_type":"bearer","access_token":"new","expires_in":3600,"refresh_token":"rotated","scope":null,"earliest_refresh_at":null}`), nil
	}))
	require.NoError(t, err)
	require.Equal(t, req.Tokens.Scope, reply.Tokens.Scope)
	require.True(t, reply.Tokens.EarliestRefreshAt.IsZero())
}
