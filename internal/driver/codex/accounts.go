package codex

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/store"
)

const (
	Connected    = "connected"
	Disconnected = "disconnected"
	Declined     = "declined"
	Reconnect    = "reconnect"

	accountName = "codex"
)

// Status is safe for the signed-in owner. No identity claims or credentials
// other than the display label belong in a status response.
type Status struct {
	Label         string `json:"label,omitempty"`
	State         string `json:"state"`
	InvalidClient bool   `json:"invalid_client,omitempty"`
}

var safeEmail = regexp.MustCompile(`^[a-zA-Z0-9._%+~-]{1,64}@[a-zA-Z0-9.-]{1,253}$`)

// Label avoids printing arbitrary identity claims in an operator's terminal.
func (r Registration) Label() string {
	if safeEmail.MatchString(r.Email) {
		return r.Email
	}

	return "ChatGPT account"
}

type accountRecord struct {
	Host            string
	Generation      uint64
	Registration    Registration
	Tokens          Tokens
	State           string
	Rotating        bool
	PendingIdentity bool
	InvalidClient   bool
	revision        []byte
}

// Accounts belongs to the runtime lock owner. Logout can invalidate a
// rotation while its helper is still running.
type Accounts struct {
	vault    *auth.Vault
	call     AccountCall
	now      func() time.Time
	mu       sync.Mutex
	renewing chan struct{}
	closed   atomic.Bool
}

func NewAccounts(v *auth.Vault, call AccountCall) *Accounts {
	return &Accounts{vault: v, call: call, now: time.Now, renewing: make(chan struct{}, 1)}
}

func (a *Accounts) load(ctx context.Context) (accountRecord, error) {
	var r accountRecord

	revision, err := a.vault.Registration(ctx, accountName, &r)
	r.revision = revision

	return r, err
}

func (a *Accounts) save(ctx context.Context, r *accountRecord) error {
	if r.Host == "" {
		r.Host = uuid.New().URN()
	}

	id, t := r.Registration, r.Tokens

	revision, err := a.vault.ReplaceRegistration(ctx, accountName, r.revision, r,
		r.Host, id.ClientID, id.Subject, id.Email, t.Access, t.Refresh, t.ID)
	if errors.Is(err, store.ErrConflict) {
		return ErrAccountChanged
	}

	r.revision = revision

	return err
}

func (a *Accounts) HostID(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	r, err := a.load(ctx)
	if err == nil && r.Host == "" {
		err = a.save(ctx, &r)
	}

	return r.Host, err
}

// Current retains the issued client and subject even after sign-out.
func (a *Accounts) Current(ctx context.Context) (Registration, error) {
	r, err := a.load(ctx)

	return r.Registration, err
}

func (a *Accounts) state(r accountRecord) string {
	switch r.State {
	case Connected:
		if !PlanGranted(r.Tokens) || (r.Rotating && len(a.renewing) == 0 && !a.now().Before(r.Tokens.ExpiresAt)) {
			return Reconnect
		}

		return Connected
	case Declined, Reconnect:
		return r.State
	default:
		return Disconnected
	}
}

func (a *Accounts) Status(ctx context.Context) (Status, error) {
	r, err := a.load(ctx)
	if err != nil {
		return Status{}, err
	}

	status := Status{State: a.state(r), InvalidClient: r.InvalidClient}
	if status.State != Disconnected {
		status.Label = r.Registration.Label()
	}

	return status, nil
}

func (a *Accounts) Connection(ctx context.Context) (string, error) {
	r, err := a.load(ctx)
	if err != nil || a.state(r) != Connected {
		return "", err
	}

	return r.Registration.Reference, nil
}

// Enroll keeps the new credentials private until the owner confirms a switch.
func (a *Accounts) Enroll(ctx context.Context, exchange Exchange, fresh bool) (AccountReply, error) {
	r, err := a.load(ctx)
	if err != nil {
		return AccountReply{}, err
	}

	previous := r.Registration
	if fresh {
		previous = Registration{}
	}

	if previous.ClientID != "" && previous.ClientID != exchange.ClientID {
		return AccountReply{}, ErrAccountChanged
	}

	if err := ctx.Err(); err != nil {
		return AccountReply{}, err
	}

	// A code may already have been redeemed. Let the helper return the
	// resulting grant even if the browser or CLI leaves, so we can revoke it.
	exchangeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()

	reply, err := a.request(exchangeCtx, AccountRequest{Operation: ExchangeCode, Exchange: exchange, Registration: previous})
	if ctx.Err() != nil {
		if errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			a.revoke(ctx, reply.Registration, reply.Tokens) != nil {
			return AccountReply{}, ErrUnusedGrant
		}

		return AccountReply{}, ctx.Err()
	}

	if err != nil {
		return AccountReply{}, err
	}

	id := reply.Registration
	if id.ClientID == "" || id.Subject == "" || id.ClientID != exchange.ClientID ||
		(previous.Subject != "" && previous.Subject != id.Subject) {
		_ = a.revoke(ctx, id, reply.Tokens)

		return AccountReply{}, ErrAccountChanged
	}

	id.Reference = previous.Reference
	if id.Reference == "" {
		id.Reference = rand.Text()
	}

	candidate := &accountRecord{
		Host: r.Host, Generation: r.Generation + 1, Registration: id, Tokens: reply.Tokens, State: Connected,
	}

	if !PlanGranted(reply.Tokens) {
		_ = a.revoke(ctx, id, reply.Tokens)

		// A declined replacement never changes the remembered registration,
		// including one the owner has disconnected and may want to resume.
		if r.Registration.ClientID == "" || (!fresh && a.state(r) != Connected) {
			candidate.State, candidate.Tokens = Declined, Tokens{}

			prior, err := a.activate(ctx, *candidate)
			if err != nil {
				return AccountReply{}, err
			}

			_ = a.revoke(ctx, prior.Registration, prior.Tokens)
		}

		return AccountReply{}, ErrDeclined
	}

	if !a.now().Before(reply.Tokens.ExpiresAt) {
		_ = a.revoke(ctx, id, reply.Tokens)

		return AccountReply{}, ErrReconnect
	}

	return AccountReply{Registration: id, pending: candidate}, nil
}

// Activation and discard must never both consume the same candidate.
func (a *Accounts) take(candidate AccountReply) accountRecord {
	a.mu.Lock()
	defer a.mu.Unlock()

	if candidate.pending == nil {
		return accountRecord{}
	}

	r := *candidate.pending
	*candidate.pending = accountRecord{}

	return r
}

// Discard revokes the grant if the operator abandons a pending switch.
func (a *Accounts) Discard(ctx context.Context, candidate AccountReply) error {
	r := a.take(candidate)

	return a.revoke(ctx, r.Registration, r.Tokens)
}

func (a *Accounts) Activate(ctx context.Context, candidate AccountReply) error {
	next := a.take(candidate)

	var (
		old accountRecord
		err error
	)

	switch {
	case next.Registration.Reference == "" || candidate.Registration != next.Registration:
		err = ErrAccountChanged
	case !a.now().Before(next.Tokens.ExpiresAt):
		err = ErrReconnect
	default:
		old, err = a.activate(ctx, next)
	}

	if err != nil {
		_ = a.revoke(ctx, next.Registration, next.Tokens)

		return err
	}

	_ = a.revoke(ctx, old.Registration, old.Tokens)

	return nil
}

func (a *Accounts) activate(ctx context.Context, candidate accountRecord) (accountRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	r, err := a.load(ctx)
	if err != nil {
		return accountRecord{}, err
	}

	if candidate.Generation != r.Generation+1 || candidate.Host != r.Host {
		return accountRecord{}, ErrAccountChanged
	}

	candidate.revision = r.revision

	return r, a.save(ctx, &candidate)
}

// Shutdown waits for a shared rotation to reach durable storage before
// the runtime lock and vault can be released.
func (a *Accounts) Shutdown() {
	a.closed.Store(true)

	a.renewing <- struct{}{}

	<-a.renewing
}

func (a *Accounts) Access(ctx context.Context, ref string) (string, error) {
	select {
	case a.renewing <- struct{}{}:
		defer func() { <-a.renewing }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	if a.closed.Load() {
		return "", context.Canceled
	}

	// Read after joining the queue. Every waiter must see the replacement
	// or the durable marker left by an interrupted rotation.
	r, err := a.load(ctx)
	if err != nil {
		return "", err
	}

	if ref == "" || ref != r.Registration.Reference {
		return "", ErrAccountChanged
	}

	if r.InvalidClient {
		return "", ErrInvalidClient
	}

	if r.State == Declined {
		return "", ErrDeclined
	}

	if r.State != Connected || !PlanGranted(r.Tokens) {
		return "", ErrReconnect
	}

	if r.PendingIdentity {
		reply, err := a.request(ctx, AccountRequest{Operation: VerifyPending, Registration: r.Registration, Tokens: r.Tokens})

		if err := a.finishRotation(ctx, &r, reply, err); err != nil {
			return "", err
		}
	}

	now := a.now()
	if r.Rotating || now.Before(r.Tokens.EarliestRefreshAt) || now.Add(time.Minute).Before(r.Tokens.ExpiresAt) {
		if now.Before(r.Tokens.ExpiresAt) {
			return r.Tokens.Access, nil
		}

		if r.Rotating {
			return "", ErrReconnect
		}

		return "", ErrUnavailable
	}

	r.Rotating = true

	a.mu.Lock()
	err = a.save(ctx, &r)
	a.mu.Unlock()

	if err != nil {
		return "", err
	}

	// A caller may time out after the refresh token has been spent. The
	// runtime lock owner stays here until the shared rotation is recorded.
	renewCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()

	reply, err := a.request(renewCtx, AccountRequest{Operation: Renew, Registration: r.Registration, Tokens: r.Tokens})

	if err := a.finishRotation(ctx, &r, reply, err); err != nil {
		return "", err
	}

	if !a.now().Before(r.Tokens.ExpiresAt) {
		return "", ErrUnavailable
	}

	return r.Tokens.Access, nil
}

func (a *Accounts) finishRotation(ctx context.Context, r *accountRecord, reply AccountReply, err error) error {
	if r.PendingIdentity && (err == ErrPendingIdentity || err == ErrNotSent) {
		return err
	}

	if err == nil || err == ErrPendingIdentity {
		switch {
		case reply.Registration.ClientID != r.Registration.ClientID || reply.Registration.Subject != r.Registration.Subject:
			err = ErrAccountChanged
		case !PlanGranted(reply.Tokens):
			err = ErrDeclined
		case r.PendingIdentity && (reply.Tokens.Access != r.Tokens.Access || reply.Tokens.ID != r.Tokens.ID || reply.Tokens.Refresh != r.Tokens.Refresh):
			err = ErrAccountChanged
		case !r.PendingIdentity && (reply.Tokens.Refresh == r.Tokens.Refresh || !a.now().Before(reply.Tokens.ExpiresAt)):
			err = ErrReconnect
		}
	}

	dropped := reply.Tokens
	if r.PendingIdentity {
		dropped = r.Tokens
	}

	switch err {
	case nil, ErrPendingIdentity:
		if !r.PendingIdentity {
			r.Tokens = reply.Tokens
		}

		if err == nil {
			r.Registration.Email = reply.Registration.Email
		}
	case ErrNotSent:
		// The helper did not receive the grant. The same token is safe to retry.
	case ErrRetryRenewal:
		// The helper confirmed the refresh token was not consumed.
		err = ErrUnavailable
	case ErrInvalidClient:
		// The client needs repair, but the grant was not reported revoked.
		r.InvalidClient, r.State = true, Reconnect
	case ErrAccountChanged, ErrReconnect:
		r.State, r.Tokens = Reconnect, Tokens{}
	case ErrDeclined:
		r.State, r.Tokens = Declined, Tokens{}
	default:
		// Transport loss or cancellation may have consumed the one-use token.
		return err
	}

	r.Rotating, r.PendingIdentity = false, err == ErrPendingIdentity

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	a.mu.Lock()
	saveErr := a.save(saveCtx, r)
	a.mu.Unlock()

	if saveErr != nil || r.State != Connected {
		_ = a.revoke(ctx, r.Registration, dropped)
	}

	if saveErr != nil {
		return saveErr
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	return err
}

func (a *Accounts) Models(ctx context.Context, ref string) ([]Model, error) {
	grant, err := a.Grant(ctx, ref)
	if err != nil {
		return nil, err
	}

	// Discovery uses the same login and token checks without spending a turn.
	auth, err := grant(ctx, func() error { return nil })
	if err != nil {
		return nil, err
	}

	reply, err := a.request(ctx, AccountRequest{Operation: ListModels, Tokens: Tokens{Access: auth.Token}})
	if err == ErrRejectedToken {
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		if err := auth.Rejected(save); err != nil {
			return nil, err
		}

		return nil, ErrReconnect
	}

	if err != nil {
		return nil, err
	}

	return reply.Models, nil
}

func (a *Accounts) Logout(ctx context.Context) error {
	a.mu.Lock()

	r, err := a.load(ctx)
	if err == nil {
		r.Generation++
		r.State, r.Rotating, r.PendingIdentity, r.InvalidClient = Disconnected, false, false, false
		err = a.save(ctx, &r)
	}

	a.mu.Unlock()

	if err != nil || r.Tokens == (Tokens{}) {
		return err
	}

	err = a.revokeGrant(ctx, r.Registration, r.Tokens)

	// The disconnect is durable before the network call. Local erasure
	// still runs if revocation fails or its caller has gone away.
	clearCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()

	r.Tokens = Tokens{}

	a.mu.Lock()
	defer a.mu.Unlock()

	if clearErr := a.save(clearCtx, &r); clearErr != nil {
		return clearErr
	}

	if err != nil {
		return errors.Join(ErrRevocationIncomplete, err)
	}

	return nil
}

// Never revoke the current token, even if a repeated exchange returned it.
func (a *Accounts) revoke(ctx context.Context, id Registration, tokens Tokens) error {
	return a.revokeGrant(context.WithoutCancel(ctx), id, tokens)
}

func (a *Accounts) revokeGrant(ctx context.Context, id Registration, tokens Tokens) error {
	if tokens.Refresh == "" || id.ClientID == "" {
		return nil
	}

	revokeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	active, err := a.load(revokeCtx)
	if err != nil || (active.State == Connected && active.Tokens.Refresh == tokens.Refresh) {
		return err
	}

	_, err = a.request(revokeCtx, AccountRequest{Operation: Revoke, Registration: id, Tokens: Tokens{Refresh: tokens.Refresh}})

	return err
}

// Treat even helper errors as untrusted input outside its private stream.
func (a *Accounts) request(ctx context.Context, req AccountRequest) (AccountReply, error) {
	if a.call == nil {
		return AccountReply{}, ErrNotSent
	}

	reply, err := a.call(ctx, req)
	if err == nil {
		return reply, nil
	}

	if errors.Is(err, ErrPendingIdentity) && (req.Operation == Renew || req.Operation == VerifyPending) {
		return reply, ErrPendingIdentity
	}

	if errors.Is(err, ErrRejectedToken) && req.Operation == ListModels {
		return AccountReply{}, ErrRejectedToken
	}

	if errors.Is(err, ErrRetryRenewal) && req.Operation == Renew {
		return AccountReply{}, ErrRetryRenewal
	}

	for _, known := range []error{ErrNotSent, ErrUnavailable, ErrReconnect, ErrInvalidClient, ErrDeclined, ErrAccountChanged, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, known) {
			return AccountReply{}, known
		}
	}

	return AccountReply{}, ErrUnavailable
}
