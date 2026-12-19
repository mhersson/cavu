package codex

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/mhersson/cavu/internal/proxy"
)

const (
	oauthIssuer        = "https://auth.openai.com"
	oauthResource      = "https://api.openai.com/v1"
	oauthDynamicClient = "dynamic_agent_client"
	oauthDiscovery     = oauthIssuer + "/.well-known/openid-configuration"
	oauthJWKS          = oauthIssuer + "/.well-known/jwks.json"
	oauthToken         = oauthIssuer + "/api/accounts/oauth/token"
	oauthRevoke        = oauthIssuer + "/api/accounts/oauth/revoke"
	oauthModels        = oauthResource + "/models"
)

// PlanGranted checks consent and renewability. The account owner checks
// expiry separately so an expired access token can still be renewed.
func PlanGranted(t Tokens) bool {
	return t.Access != "" && t.Refresh != "" && !t.ExpiresAt.IsZero() &&
		slices.Contains(strings.Fields(t.Scope), "chatgpt.tokens.use.direct")
}

// AccountOperation runs only in the isolated helper. No HTTP or OIDC error
// text may cross its boundary, as either can contain credentials.
func AccountOperation(ctx context.Context, req AccountRequest) (AccountReply, error) {
	return accountOperation(ctx, req, http.DefaultTransport)
}

type oauthTransport struct {
	http.RoundTripper
}

// The same limits apply to OIDC discovery and direct requests.
func (t oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.String() {
	case oauthDiscovery, oauthJWKS, oauthToken, oauthRevoke, oauthModels:
	default:
		return nil, ErrUnavailable
	}

	res, err := t.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, ErrUnavailable
	}

	res.Body = http.MaxBytesReader(nil, res.Body, 4<<20)

	return res, nil
}

func accountOperation(ctx context.Context, req AccountRequest, transport http.RoundTripper) (AccountReply, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	client := &http.Client{
		Transport:     oauthTransport{transport},
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	switch req.Operation {
	case ListModels:
		return listModels(ctx, client, req.Tokens.Access)
	case ExchangeCode:
		x := req.Exchange
		if x.ClientID == "" || x.ClientID == oauthDynamicClient || x.Code == "" ||
			x.Nonce == "" || x.Verifier == "" || x.RedirectURI == "" {
			return AccountReply{}, ErrReconnect
		}

		if req.Registration.ClientID != "" && req.Registration.ClientID != x.ClientID {
			return AccountReply{}, ErrAccountChanged
		}

		return exchangeTokens(ctx, client, req, url.Values{
			"grant_type": {"authorization_code"}, "client_id": {x.ClientID},
			"code": {x.Code}, "code_verifier": {x.Verifier}, "redirect_uri": {x.RedirectURI},
			"resource": {oauthResource},
		})
	case Renew, Revoke, VerifyPending:
		id := req.Registration.ClientID
		if id == "" || id == oauthDynamicClient || req.Tokens.Refresh == "" {
			return AccountReply{}, ErrReconnect
		}

		if req.Operation == Revoke {
			return AccountReply{}, revokeTokens(ctx, client, id, req.Tokens.Refresh)
		}

		if req.Registration.Subject == "" {
			return AccountReply{}, ErrReconnect
		}

		if req.Operation == VerifyPending {
			return verifyRotated(ctx, client, req.Registration, req.Tokens)
		}

		return exchangeTokens(ctx, client, req, url.Values{
			"grant_type": {"refresh_token"}, "client_id": {id},
			"refresh_token": {req.Tokens.Refresh}, "resource": {oauthResource},
		})
	default:
		return AccountReply{}, ErrUnavailable
	}
}

// The refresh token is only in the form. A transport can still read the
// body after returning an error, so seal it before declaring it unsent.
type refreshBody struct {
	io.ReadCloser
	mu              sync.Mutex
	started, sealed bool
}

func (b *refreshBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.sealed {
		return 0, io.ErrClosedPipe
	}

	b.started = true

	return b.ReadCloser.Read(p)
}

func (b *refreshBody) sealUnsent() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.sealed = true

	return !b.started
}

func oauthRequest(ctx context.Context, client *http.Client, endpoint string, form url.Values, access string) (int, []byte, error) {
	method := http.MethodGet

	var body io.Reader

	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, nil, ErrUnavailable
	}

	var refresh *refreshBody

	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		if form.Get("grant_type") == "refresh_token" {
			refresh = &refreshBody{ReadCloser: req.Body}
			req.Body, req.GetBody = refresh, nil
		}
	}

	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}

	res, err := client.Do(req)
	if err != nil {
		if refresh != nil && refresh.sealUnsent() {
			return 0, nil, ErrRetryRenewal
		}

		return 0, nil, ErrUnavailable
	}
	defer res.Body.Close()

	if refresh != nil && res.StatusCode == http.StatusTooManyRequests {
		return res.StatusCode, nil, ErrRetryRenewal
	}

	if endpoint == oauthRevoke {
		// RFC 7009 section 2.2 says to ignore the response body.
		return res.StatusCode, nil, nil
	}

	data, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, nil, ErrUnavailable
	}

	return res.StatusCode, data, nil
}

// A failed transport or an unrecognized response does not establish whether
// a rotating refresh token was consumed.
func grantFailure(data []byte) error {
	var reply struct {
		Error  json.RawMessage
		Reason string `json:"error_reason"`
	}

	if json.Unmarshal(data, &reply) != nil {
		return ErrUnavailable
	}

	var code string

	if json.Unmarshal(reply.Error, &code) != nil {
		var nested struct{ Code string }
		if json.Unmarshal(reply.Error, &nested) == nil {
			code = nested.Code
		}
	}

	for _, value := range []string{code, reply.Reason} {
		switch value {
		case "invalid_client":
			return ErrInvalidClient
		case "invalid_grant", "invalid_refresh_token", "token_expired",
			"refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
			return ErrReconnect
		}
	}

	return ErrUnavailable
}

func exchangeTokens(ctx context.Context, client *http.Client, req AccountRequest, form url.Values) (AccountReply, error) {
	status, data, err := oauthRequest(ctx, client, oauthToken, form, "")
	if err != nil {
		return AccountReply{}, err
	}

	if status != http.StatusOK {
		if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden {
			return AccountReply{}, grantFailure(data)
		}

		return AccountReply{}, ErrUnavailable
	}

	var reply struct {
		Access   string           `json:"access_token"`
		Refresh  string           `json:"refresh_token"`
		ID       string           `json:"id_token"`
		Kind     string           `json:"token_type"`
		Expires  int64            `json:"expires_in"`
		Scope    *string          `json:"scope"`
		Earliest *json.RawMessage `json:"earliest_refresh_at"`
	}

	if json.Unmarshal(data, &reply) != nil || reply.Access == "" ||
		!strings.EqualFold(reply.Kind, "Bearer") || reply.Expires <= 0 || reply.Expires > 86400 {
		return AccountReply{}, ErrUnavailable
	}

	received := time.Now().UTC()
	tokens := Tokens{
		ReceivedAt: received,
		Access:     reply.Access, Refresh: reply.Refresh, ID: reply.ID,
		ExpiresAt: received.Add(time.Duration(reply.Expires) * time.Second),
	}

	if req.Operation == Renew && reply.Scope == nil {
		// OAuth allows omission of an unchanged scope on refresh.
		tokens.Scope = req.Tokens.Scope
	} else if reply.Scope != nil {
		tokens.Scope = *reply.Scope
	}

	if reply.Earliest != nil {
		var sec int64
		if json.Unmarshal(*reply.Earliest, &sec) == nil {
			tokens.EarliestRefreshAt = time.Unix(sec, 0).UTC()
		} else if json.Unmarshal(*reply.Earliest, &tokens.EarliestRefreshAt) != nil {
			return AccountReply{}, ErrUnavailable
		}
	}

	reg := req.Registration
	if req.Operation == Renew {
		if reply.Refresh == "" || reply.Refresh == req.Tokens.Refresh {
			return AccountReply{}, ErrUnavailable
		}

		if reply.ID == "" {
			tokens.ID = req.Tokens.ID

			return AccountReply{Registration: reg, Tokens: tokens}, nil
		}

		verified, err := verifyRotated(ctx, client, reg, tokens)
		if err != nil && err != ErrPendingIdentity {
			_ = revokeTokens(ctx, client, reg.ClientID, tokens.Refresh)
		}

		return verified, err
	}

	reg.ClientID = req.Exchange.ClientID

	reg, err = verifyIdentity(ctx, client, reg, tokens, req.Exchange.Nonce)
	if err != nil {
		if tokens.Refresh != "" {
			_ = revokeTokens(ctx, client, req.Exchange.ClientID, tokens.Refresh)
		}

		return AccountReply{}, err
	}

	return AccountReply{Registration: reg, Tokens: tokens}, nil
}

func verifyRotated(ctx context.Context, client *http.Client, previous Registration, tokens Tokens) (AccountReply, error) {
	reg, err := verifyIdentity(ctx, client, previous, tokens, "")
	if err == ErrUnavailable {
		// The old refresh token was consumed. Seal the replacement without
		// accepting its identity until discovery and signature checks succeed.
		return AccountReply{Registration: previous, Tokens: tokens}, ErrPendingIdentity
	}

	if err != nil {
		return AccountReply{}, err
	}

	return AccountReply{Registration: reg, Tokens: tokens}, nil
}

func verifyIdentity(ctx context.Context, client *http.Client, reg Registration, tokens Tokens, nonce string) (Registration, error) {
	signed, err := jose.ParseSignedCompact(tokens.ID, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || len(signed.Signatures) != 1 || signed.Signatures[0].Header.KeyID == "" {
		return Registration{}, ErrReconnect
	}

	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), oauthIssuer)
	if err != nil {
		return Registration{}, ErrUnavailable
	}

	var metadata struct {
		JWKS string `json:"jwks_uri"`
	}

	if provider.Claims(&metadata) != nil || metadata.JWKS != oauthJWKS {
		return Registration{}, ErrUnavailable
	}

	// A remote key set reports fetch and signature failures alike. Fetch
	// once here so only a failed lookup can defer identity verification.
	status, data, _ := oauthRequest(ctx, client, metadata.JWKS, nil, "")

	var keys jose.JSONWebKeySet

	if status != http.StatusOK || json.Unmarshal(data, &keys) != nil || len(keys.Keys) == 0 {
		return Registration{}, ErrUnavailable
	}

	var signing oidc.StaticKeySet

	for _, k := range keys.Key(signed.Signatures[0].Header.KeyID) {
		if pub, ok := k.Key.(*rsa.PublicKey); ok && (k.Use == "" || k.Use == "sig") && (k.Algorithm == "" || k.Algorithm == oidc.RS256) {
			signing.PublicKeys = append(signing.PublicKeys, pub)
		}
	}

	config := &oidc.Config{ClientID: reg.ClientID, SupportedSigningAlgs: []string{oidc.RS256}}
	// Delayed key lookup must check identity at receipt. The account manager
	// separately checks access-token expiry at the time of each request.
	if !tokens.ReceivedAt.IsZero() && !tokens.ReceivedAt.After(time.Now()) {
		config.Now = func() time.Time { return tokens.ReceivedAt }
	}

	verifier := oidc.NewVerifier(oauthIssuer, &signing, config)

	id, err := verifier.Verify(ctx, tokens.ID)
	if err != nil || id.Subject == "" || (nonce != "" && id.Nonce != nonce) {
		return Registration{}, ErrReconnect
	}

	var claims struct {
		Email           string
		AuthorizedParty string `json:"azp"`
	}

	if id.Claims(&claims) != nil || ((len(id.Audience) > 1 || claims.AuthorizedParty != "") && claims.AuthorizedParty != reg.ClientID) ||
		(id.AccessTokenHash != "" && id.VerifyAccessToken(tokens.Access) != nil) {
		return Registration{}, ErrReconnect
	}

	if reg.Subject != "" && id.Subject != reg.Subject {
		return Registration{}, ErrAccountChanged
	}

	reg.Subject, reg.Email = id.Subject, claims.Email

	return reg, nil
}

func revokeTokens(ctx context.Context, client *http.Client, id, refresh string) error {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), oauthIssuer)
	if err != nil {
		return ErrUnavailable
	}

	var metadata struct {
		Endpoint string `json:"revocation_endpoint"`
	}

	if provider.Claims(&metadata) != nil || metadata.Endpoint != oauthRevoke {
		return ErrUnavailable
	}

	form := url.Values{
		"token": {refresh}, "token_type_hint": {"refresh_token"}, "client_id": {id},
	}

	// Revocation is idempotent, including when the initial response is lost.
	status, _, _ := oauthRequest(ctx, client, metadata.Endpoint, form, "")
	if status == 0 || status >= 500 {
		select {
		case <-ctx.Done():
			return ErrUnavailable
		case <-time.After(250 * time.Millisecond):
			status, _, _ = oauthRequest(ctx, client, metadata.Endpoint, form, "")
		}
	}

	if status != http.StatusOK {
		return ErrUnavailable
	}

	return nil
}

func listModels(ctx context.Context, client *http.Client, access string) (AccountReply, error) {
	if access == "" {
		return AccountReply{}, ErrReconnect
	}

	status, data, _ := oauthRequest(ctx, client, oauthModels, nil, access)
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		if responseFailure(&proxy.Diagnostic{Status: status}, data) == proxy.RejectedToken {
			return AccountReply{}, ErrRejectedToken
		}

		if status == http.StatusUnauthorized {
			return AccountReply{}, ErrReconnect
		}

		return AccountReply{}, ErrDeclined
	default:
		return AccountReply{}, ErrUnavailable
	}

	var catalog struct {
		Models []struct {
			Slug, Visibility string
			DisplayName      string `json:"display_name"`
		}
	}

	if json.Unmarshal(data, &catalog) != nil || catalog.Models == nil {
		return AccountReply{}, ErrUnavailable
	}

	var result AccountReply

	for _, m := range catalog.Models {
		if m.Visibility == "list" && m.Slug != "" {
			result.Models = append(result.Models, Model{ID: m.Slug, Name: m.DisplayName})
		}
	}

	return result, nil
}
