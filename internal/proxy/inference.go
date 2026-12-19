package proxy

import (
	"context"
	"net/http"
	"time"
)

// Policy is the entire authority of one disposable model route.
type Policy struct {
	ID, StandIn, Model string
	WebTools, Screen   bool
	Limit              int
	Deadline           time.Time
}

// Authorization is private to the controlling process and its trusted proxy.
// Only a successful reply carries a credential, valid for one upstream attempt.
type Authorization struct {
	Token, Failure string
}

type Authorize func(ctx context.Context, sequence int) Authorization

type InferenceFactory func(Policy, Authorize, func(Usage), func(string)) (http.Handler, error)

// Failure codes are safe to report on the progress channel.
const (
	LimitReached   = "limit"
	Unavailable    = "unavailable"
	Reconnect      = "reconnect"
	InvalidRequest = "invalid_request"
	UsageLimit     = "usage_limit"
	Revoked        = "revoked"
)
