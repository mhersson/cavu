package codex

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/proxy"
)

// The integration binary links a scripted endpoint here. There is no
// runtime override, including in a replay or a project's environment.
var responsesURL = oauthResource + "/responses"

const requestLimit = 64 << 20 // Up to 32 MiB of task images, base64 encoded, plus history.

// BlockHost keeps a project wildcard from opening a second model route.
func BlockHost(host string) bool {
	for _, domain := range []string{"openai.com", "chatgpt.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}

	return false
}

type inferenceRoute struct {
	policy    proxy.Policy
	authorize proxy.Authorize
	usage     func(proxy.Usage)
	failure   func(string, proxy.Diagnostic)
	transport http.RoundTripper
	queue     chan struct{}
	active    chan struct{}
	sequence  int
	failed    bool
}

func Inference(p proxy.Policy, authorize proxy.Authorize, usage func(proxy.Usage), failure func(string, proxy.Diagnostic)) (http.Handler, error) {
	if p.ID == "" || p.StandIn == "" || p.Model == "" || p.Limit < 1 || p.Deadline.IsZero() ||
		(p.Screen && (p.WebTools || p.Limit != 1)) || authorize == nil {
		return nil, errors.New("invalid inference grant")
	}

	var protocols http.Protocols
	protocols.SetHTTP1(true)

	return &inferenceRoute{
		policy: p, authorize: authorize, usage: usage, failure: failure,
		queue: make(chan struct{}, 2), active: make(chan struct{}, 1),
		// One fresh HTTP/1 connection per admission. No transport-level
		// retries, proxy from the environment, redirects or decompression.
		transport: &http.Transport{
			Protocols: &protocols, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 64 << 10,
			TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 2 * time.Minute,
		},
	}, nil
}

func (h *inferenceRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.RequestURI != "/v1/responses" || r.URL.IsAbs() || r.URL.RequestURI() != r.RequestURI ||
		len(r.Header.Values("Upgrade")) > 0 || strings.Contains(strings.ToLower(strings.Join(r.Header.Values("Connection"), ",")), "upgrade") {
		w.WriteHeader(http.StatusNotFound)

		return
	}

	if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(
		[]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.policy.StandIn)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)

		return
	}

	// Inspect one body at a time. A second call must not interrupt an
	// answer that is streaming on the final permitted request.
	select {
	case h.queue <- struct{}{}:
		defer func() { <-h.queue }()
	default:
		w.WriteHeader(http.StatusTooManyRequests)

		return
	}

	ctx, cancel := context.WithDeadline(r.Context(), h.policy.Deadline)
	defer cancel()

	select {
	case h.active <- struct{}{}:
		defer func() { <-h.active }()
	case <-ctx.Done():
		w.WriteHeader(http.StatusForbidden)

		return
	}

	rc := http.NewResponseController(w)

	readDeadline := time.Now().Add(30 * time.Second)
	if h.policy.Deadline.Before(readDeadline) {
		readDeadline = h.policy.Deadline
	}

	_ = rc.SetReadDeadline(readDeadline)
	_ = rc.SetWriteDeadline(h.policy.Deadline)

	if ctx.Err() != nil {
		w.WriteHeader(http.StatusForbidden)

		return
	}

	if r.ContentLength > requestLimit || len(r.Header.Values("Content-Encoding")) != 0 || len(r.Trailer) != 0 {
		code := "local_request_headers"
		if r.ContentLength > requestLimit {
			code = "local_request_size"
		}

		h.report(w, proxy.InvalidRequest, proxy.Diagnostic{Code: code})

		return
	}

	body, refused := validateRequest(http.MaxBytesReader(w, r.Body, requestLimit), h.policy)

	_ = rc.SetReadDeadline(h.policy.Deadline)

	if body == nil || len(r.Trailer) != 0 {
		if len(r.Trailer) != 0 {
			refused = proxy.Diagnostic{Code: "local_request_headers"}
		}

		h.report(w, proxy.InvalidRequest, refused)

		return
	}

	if ctx.Err() != nil || h.failed {
		w.WriteHeader(http.StatusForbidden)

		return
	}

	if h.sequence >= h.policy.Limit {
		h.fail(w, proxy.LimitReached)

		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, responsesURL, bytes.NewReader(body))
	if err != nil {
		h.fail(w, proxy.Unavailable)

		return
	}

	h.sequence++

	auth := h.authorize(ctx, h.sequence)
	if ctx.Err() != nil {
		w.WriteHeader(http.StatusForbidden)

		return
	}

	if auth.Failure != "" || auth.Token == "" {
		h.fail(w, auth.Failure)

		return
	}

	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	req.Header.Set("User-Agent", "CAVU")

	res, err := h.transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() == nil {
			h.fail(w, proxy.Unavailable)
		} else {
			w.WriteHeader(http.StatusForbidden)
		}

		return
	}
	defer res.Body.Close()

	d := proxy.Diagnostic{Status: res.StatusCode}

	ids := res.Header.Values("X-Request-Id")
	if len(ids) == 0 {
		ids = res.Header.Values("X-Oai-Request-Id")
	}

	if len(ids) == 1 {
		d.RequestID = ids[0]
	}

	contentType := res.Header.Get("Content-Type")
	kind, _, typeErr := mime.ParseMediaType(contentType)
	encodings := res.Header.Values("Content-Encoding")

	var (
		started bool
		reason  string
	)

	switch {
	case res.StatusCode != http.StatusOK:
		data, err := io.ReadAll(io.LimitReader(res.Body, (64<<10)+1))
		if err != nil || len(data) > 64<<10 {
			data = nil
		}

		reason = responseFailure(&d, data)
	case len(res.Header.Values("Content-Type")) > 1 || (contentType != "" && typeErr != nil):
		reason, d.Code = proxy.Unavailable, "invalid_content_type"
	case kind == "application/json":
		reason, d.Code = proxy.Unavailable, "unexpected_json_response"
	case kind == "text/html":
		reason, d.Code = proxy.Unavailable, "unexpected_html_response"
	case contentType != "" && kind != "text/event-stream":
		reason, d.Code = proxy.Unavailable, "unexpected_content_type"
	case len(encodings) > 1 || (len(encodings) == 1 && !strings.EqualFold(encodings[0], "identity")):
		reason, d.Code = proxy.Unavailable, "unexpected_content_encoding"
	default:
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")

		started, reason = h.stream(w, res.Body, auth.Token, &d, contentType == "")
	}

	if reason != "" && ctx.Err() == nil {
		if started {
			w = nil // The status is committed. End the stream without an error body.
		}

		for _, field := range []*string{&d.Code, &d.Param, &d.RequestID} {
			if strings.Contains(*field, auth.Token) || strings.Contains(*field, h.policy.StandIn) {
				*field = ""
			}
		}

		h.report(w, reason, d)
	}
}

func (h *inferenceRoute) fail(w http.ResponseWriter, reason string) {
	h.report(w, reason, proxy.Diagnostic{})
}

func (h *inferenceRoute) report(w http.ResponseWriter, reason string, d proxy.Diagnostic) {
	// The host revokes the grant on failure. Deny a queued call even if
	// it wakes before that revocation reaches the sidecar.
	h.failed = true

	var status int

	switch reason {
	case proxy.LimitReached, proxy.UsageLimit, proxy.Throttled:
		status = http.StatusTooManyRequests
	case proxy.InvalidRequest:
		status = http.StatusBadRequest
	case proxy.Reconnect, proxy.RejectedToken, proxy.Restricted, proxy.Revoked, proxy.Paused, proxy.Registration:
		status = http.StatusForbidden
	default:
		reason, status = proxy.Unavailable, http.StatusBadGateway
	}

	if h.failure != nil {
		h.failure(reason, d.Safe(reason))
	}

	if w != nil {
		w.WriteHeader(status)
	}
}
