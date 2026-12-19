package proxy

import (
	"context"
	"net/http"
	"regexp"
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
	Rejected       func(context.Context) error `json:"-"` // host only, for confirmed revocation
}

type Authorize func(ctx context.Context, sequence int) Authorization

type InferenceFactory func(Policy, Authorize, func(Usage), func(string, Diagnostic)) (http.Handler, error)

// Failure codes are safe to report on the progress channel.
const (
	LimitReached   = "limit"
	Unavailable    = "unavailable"
	Reconnect      = "reconnect"
	RejectedToken  = "rejected_token"
	Restricted     = "restricted"
	Throttled      = "throttled"
	Paused         = "paused"
	Registration   = "registration"
	InvalidRequest = "invalid_request"
	UsageLimit     = "usage_limit"
	Revoked        = "revoked"
)

// Diagnostic carries machine-readable fields only. No upstream message or
// raw headers belong on the progress stream.
type Diagnostic struct {
	Status    int       `json:",omitempty"`
	Code      string    `json:",omitempty"`
	Param     string    `json:",omitempty"`
	RequestID string    `json:",omitempty"`
	ResetsAt  time.Time `json:",omitzero"`
}

var (
	errorCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	paramPath = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+|\[[0-9]{1,6}\])*$`)
	requestID = regexp.MustCompile(`^(req[_-][a-zA-Z0-9_-]{1,96}|[0-9a-fA-F]{16,64}|[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})$`)
)

// Safe checks the adapter's bounded identifiers again at the sidecar boundary.
func (d Diagnostic) Safe(reason string) Diagnostic {
	if d.Status < 100 || d.Status > 599 {
		d.Status = 0
	}

	if !errorCode.MatchString(d.Code) {
		d.Code = ""
	}

	if len(d.Param) > 128 || !paramPath.MatchString(d.Param) {
		d.Param = ""
	}

	if !requestID.MatchString(d.RequestID) {
		d.RequestID = ""
	}

	d.ResetsAt = d.ResetsAt.UTC()
	if reason != UsageLimit || !d.ResetsAt.After(time.Now()) || d.ResetsAt.Year() > 9999 {
		d.ResetsAt = time.Time{}
	}

	return d
}
