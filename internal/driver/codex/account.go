package codex

import (
	"context"
	"errors"
	"time"
)

// Registration identifies one issued client and its verified subject. Only
// its opaque Reference may cross into task history.
type Registration struct {
	Reference, ClientID, Subject, Email string
}

// Tokens stays in the account vault and the isolated authorization helper.
type Tokens struct {
	Access, Refresh, ID, Scope               string
	ReceivedAt, ExpiresAt, EarliestRefreshAt time.Time
}

type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Exchange struct {
	ClientID, Code, Verifier, RedirectURI, Nonce string
}

// AccountRequest is sent once, on a private runtime stream, to a helper.
type AccountRequest struct {
	Operation    string
	Exchange     Exchange
	Registration Registration
	Tokens       Tokens
}

const (
	ExchangeCode  = "exchange"
	Renew         = "refresh"
	VerifyPending = "verify-pending"
	Revoke        = "revoke"
	ListModels    = "models"
)

type AccountReply struct {
	Registration Registration
	Tokens       Tokens
	Models       []Model
	pending      *accountRecord
}

// AccountCall runs an isolated operation. An unsuccessful rotation may only
// be repeated when a definite rejection proves that it did not take effect.
type AccountCall func(context.Context, AccountRequest) (AccountReply, error)

var (
	ErrUnusedGrant          = errors.New("check connected apps in ChatGPT to revoke the unused grant")
	ErrRevocationIncomplete = errors.New("signed out locally, check connected apps in ChatGPT to revoke access")
	ErrNotSent              = errors.New("ChatGPT request could not start, check the runtime and rebuild the sandbox image with cavu image build")
	ErrRetryRenewal         = errors.New("ChatGPT renewal could not proceed, retry later")
	ErrPendingIdentity      = errors.New("ChatGPT identity verification is pending, retry later")
	ErrRejectedToken        = errors.New("ChatGPT revoked or invalidated the access token")
	ErrReconnect            = errors.New("reconnect the ChatGPT account")
	ErrInvalidClient        = errors.New("check the ChatGPT client registration before signing in again")
	ErrDeclined             = errors.New("authorize ChatGPT plan use before starting tasks")
	ErrUnavailable          = errors.New("ChatGPT authorization service is unavailable, retry later")
	ErrAccountChanged       = errors.New("the ChatGPT account changed, reconnect the original account")
)
