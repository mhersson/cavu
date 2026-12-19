package codex

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"
)

const callbackPath = "/auth/callback"

// Login owns a single loopback callback. Only the owner receives URL.
type Login struct {
	URL    string
	done   <-chan struct{}
	cause  func() error
	cancel context.CancelFunc
	result chan loginResult
	used   atomic.Bool
	closed chan struct{}
}

type loginResult struct {
	exchange Exchange
	err      error
}

func loginRandom() string {
	var b [32]byte

	_, _ = rand.Read(b[:])

	return base64.RawURLEncoding.EncodeToString(b[:])
}

func BeginLogin(parent context.Context, port int, hostID, clientID string) (*Login, error) {
	if port < 0 || port > 65535 || hostID == "" || clientID == oauthDynamicClient {
		return nil, errors.New("invalid callback port or ChatGPT registration")
	}

	var config net.ListenConfig

	listener, err := config.Listen(parent, "tcp4", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	l := &Login{done: ctx.Done(), cause: ctx.Err, cancel: cancel, result: make(chan loginResult, 1), closed: make(chan struct{})}
	host := listener.Addr().String()
	state := loginRandom()
	ex := Exchange{ClientID: clientID, RedirectURI: "http://" + host + callbackPath, Nonce: loginRandom(), Verifier: loginRandom()}
	challenge := sha256.Sum256([]byte(ex.Verifier))

	q := url.Values{
		"client_id": {clientID}, "ext_agent_host_id": {hostID}, "response_type": {"code"},
		"redirect_uri": {ex.RedirectURI}, "resource": {oauthResource},
		"scope": {"openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"},
		"state": {state}, "nonce": {ex.Nonce}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	if clientID == "" {
		q.Set("client_id", oauthDynamicClient)
		q.Set("agent_name_hint", "CAVU")
	}

	l.URL = oauthIssuer + "/api/accounts/authorize?" + q.Encode()
	server := &http.Server{
		Handler: l.callback(host, state, ex), ErrorLog: log.New(io.Discard, "", 0),
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	server.SetKeepAlivesEnabled(false)

	served := make(chan struct{})

	go func() {
		defer close(served)

		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			cancel()
		}
	}()

	go func() {
		defer close(l.closed)

		<-ctx.Done()

		shutdown, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()

		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}

		// Shutdown can win the race with Serve registering its listener.
		<-served
	}()

	return l, nil
}

func (l *Login) Close() {
	l.cancel()
	<-l.closed
}

func (l *Login) Wait() (Exchange, error) {
	defer l.Close()

	select {
	case <-l.done:
		return Exchange{}, l.cause()
	case r := <-l.result:
		return r.exchange, r.err
	}
}

func (l *Login) callback(host, state string, ex Exchange) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || r.Method != http.MethodGet || r.Host != host || r.URL.IsAbs() || r.URL.EscapedPath() != callbackPath ||
			subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 || !singleParams(q) {
			http.Error(w, "Invalid callback.", http.StatusBadRequest)

			return
		}

		result := finishLogin(q, ex)

		if !l.used.CompareAndSwap(false, true) || l.cause() != nil {
			http.Error(w, "Expired callback.", http.StatusGone)

			return
		}

		_, _ = io.WriteString(w, "Return to CAVU to finish signing in. You can close this tab.")

		l.result <- result
	}
}

func singleParams(q url.Values) bool {
	for _, v := range q {
		if len(v) != 1 {
			return false
		}
	}

	return true
}

func finishLogin(q url.Values, ex Exchange) loginResult {
	client := q.Get("client_id")
	switch {
	case q.Has("iss") && q.Get("iss") != oauthIssuer:
		return loginResult{err: errors.New("unexpected issuer, sign in again")}
	case q.Get("error") == "access_denied" && !q.Has("code"):
		return loginResult{err: ErrDeclined}
	case q.Has("error") || q.Get("code") == "" || client == oauthDynamicClient:
		return loginResult{err: errors.New("ChatGPT authorization failed, sign in again")}
	case ex.ClientID == "" && client == "", ex.ClientID != "" && q.Has("client_id") && client != ex.ClientID:
		return loginResult{err: ErrAccountChanged}
	}

	if ex.ClientID == "" {
		ex.ClientID = client
	}

	ex.Code = q.Get("code")

	return loginResult{exchange: ex}
}
