package codex

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func callbackParams(t *testing.T, login *Login) url.Values {
	t.Helper()

	u, err := url.Parse(login.URL)
	require.NoError(t, err)
	require.Equal(t, "https://auth.openai.com/api/accounts/authorize", u.Scheme+"://"+u.Host+u.Path)
	require.Equal(t, "S256", u.Query().Get("code_challenge_method"))
	require.Equal(t, "host", u.Query().Get("ext_agent_host_id"))

	return u.Query()
}

func deliverLogin(t *testing.T, method, addr, host string, expected int) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, addr, nil)
	require.NoError(t, err)

	if host != "" {
		req.Host = host
	}

	client := http.Client{Transport: &http.Transport{}, Timeout: 2 * time.Second}
	res, err := client.Do(req)
	require.NoError(t, err)

	defer res.Body.Close()

	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Equal(t, expected, res.StatusCode)
	assert.Equal(t, "no-store", res.Header.Get("Cache-Control"))
	assert.NotContains(t, string(data), "private-code")
}

func TestLoginCallback(t *testing.T) {
	l, err := BeginLogin(t.Context(), 0, "host", "")
	require.NoError(t, err)

	defer l.Close()

	q := callbackParams(t, l)
	require.Equal(t, oauthDynamicClient, q.Get("client_id"))
	require.Equal(t, "CAVU", q.Get("agent_name_hint"))
	redirect := q.Get("redirect_uri")
	require.True(t, strings.HasPrefix(redirect, "http://127.0.0.1:"))

	valid := "?code=private-code&client_id=issued&state=" + q.Get("state")

	deliverLogin(t, "GET", redirect+"?state=expired&error=access_denied", "", 400)
	deliverLogin(t, "GET", redirect+valid+"&state=again", "", 400)
	deliverLogin(t, "GET", redirect+valid+"&code=again", "", 400)
	deliverLogin(t, "GET", redirect+valid, "attacker.invalid", 400)
	deliverLogin(t, "POST", redirect+valid, "", 400)
	deliverLogin(t, "GET", strings.Replace(redirect, "callback", "%63allback", 1)+valid, "", 400)
	deliverLogin(t, "GET", redirect+valid, "", 200)
	deliverLogin(t, "GET", redirect+valid, "", 410)

	ex, err := l.Wait()
	require.NoError(t, err)
	assert.Equal(t, redirect, ex.RedirectURI)
	assert.Equal(t, "issued", ex.ClientID)
	assert.Equal(t, "private-code", ex.Code)
	assert.Equal(t, q.Get("nonce"), ex.Nonce)
	assert.NotContains(t, l.URL, ex.Verifier)
	challenge := sha256.Sum256([]byte(ex.Verifier))
	assert.Equal(t, q.Get("code_challenge"), base64.RawURLEncoding.EncodeToString(challenge[:]))

	u, err := url.Parse(redirect)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	again, err := BeginLogin(t.Context(), port, "host", "issued")
	require.NoError(t, err)

	defer again.Close()

	next := callbackParams(t, again)
	assert.Equal(t, redirect, next.Get("redirect_uri"))
	assert.Equal(t, "issued", next.Get("client_id"))
	assert.False(t, next.Has("agent_name_hint"))

	for _, k := range []string{"state", "nonce", "code_challenge"} {
		assert.NotEqual(t, q.Get(k), next.Get(k))
	}

	deliverLogin(t, "GET", redirect+valid, "", 400)
	deliverLogin(t, "GET", redirect+"?state="+next.Get("state")+"&code=private-code", "", 200)

	ex, err = again.Wait()
	require.NoError(t, err)
	assert.Equal(t, "issued", ex.ClientID)
}

func TestLoginErrors(t *testing.T) {
	for _, test := range []struct {
		client, query string
		err           error
	}{
		{"", "error=access_denied", ErrDeclined},
		{"", "code=private-code", ErrAccountChanged},
		{"issued", "code=private-code&client_id=other", ErrAccountChanged},
		{"", "code=private-code&client_id=dynamic_agent_client", nil},
		{"issued", "code=private-code&iss=https://other", nil},
		{"issued", "code=private-code&error=bad", nil},
	} {
		l, err := BeginLogin(t.Context(), 0, "host", test.client)
		require.NoError(t, err)
		q := callbackParams(t, l)
		deliverLogin(t, "GET", q.Get("redirect_uri")+"?state="+q.Get("state")+"&"+test.query, "", 200)

		ex, err := l.Wait()
		require.Error(t, err)
		assert.Empty(t, ex)
		assert.NotContains(t, err.Error(), "private-code")

		if test.err != nil {
			require.ErrorIs(t, err, test.err)
		}
	}
}

func TestLoginCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	l, err := BeginLogin(ctx, 0, "host", "")
	require.NoError(t, err)
	u, err := url.Parse(callbackParams(t, l).Get("redirect_uri"))
	require.NoError(t, err)
	cancel()

	_, err = l.Wait()
	require.ErrorIs(t, err, context.Canceled)
	listener, err := net.Listen("tcp4", u.Host)
	require.NoError(t, err)
	require.NoError(t, listener.Close())
}
