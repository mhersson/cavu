package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/mhersson/cavu/internal/api"
	"github.com/mhersson/cavu/internal/driver/codex"
)

// One operation owns the connection through activation or discard. Only the
// login goroutine holds the candidate and only its session can decide on it.
type webAccounts struct {
	app *app

	mu          sync.Mutex
	closed      bool
	active      *webOperation
	lastSession string
	lastError   string
}

type webOperation struct {
	session string
	cancel  context.CancelFunc
	done    chan struct{}
	confirm chan struct{}
	decided bool
	attempt api.SignInAttempt
}

func (w *webAccounts) Account(ctx context.Context, session string, in api.ChatGPTAction) (api.ChatGPTStatus, error) {
	switch in.Action {
	case "":
		return w.status(ctx, session), nil
	case "confirm", "cancel":
		return w.decide(ctx, session, in)
	}

	login := in.Action == "login" || in.Action == "switch"

	// The callback outlives the request that displays its address.
	parent := ctx
	if login {
		parent = context.WithoutCancel(ctx)
	}

	expires, ok, err := w.app.store.SessionExpiry(ctx, session)
	if err != nil || !ok || !expires.After(time.Now()) {
		return api.ChatGPTStatus{}, api.ErrAccountConflict
	}

	if limit := time.Now().Add(5 * time.Minute); expires.After(limit) {
		expires = limit
	}

	work, cancel := context.WithDeadline(parent, expires)
	op := &webOperation{session: session, cancel: cancel, done: make(chan struct{}), confirm: make(chan struct{})}

	w.mu.Lock()
	if w.closed || w.active != nil {
		w.mu.Unlock()
		cancel()

		return api.ChatGPTStatus{}, api.ErrAccountConflict
	}

	w.active, w.lastSession, w.lastError = op, "", ""
	w.mu.Unlock()

	// Logout may have raced the reservation above.
	if w.checkSession(work, op) != nil {
		w.complete(op, nil)

		return api.ChatGPTStatus{}, api.ErrAccountConflict
	}

	if login {
		if err := w.begin(work, op, in.Action == "switch"); err != nil {
			w.complete(op, err)
		}

		return w.status(ctx, session), nil
	}

	if in.Action == "logout" {
		// Once authorized, finish revocation even if the browser leaves.
		revoke, stop := context.WithTimeout(context.WithoutCancel(work), 30*time.Second)
		defer stop()

		err := w.app.accounts.Logout(revoke)
		w.complete(op, err)

		status := w.status(ctx, session)
		status.Error = cmp.Or(accountError(err), status.Error)

		return status, nil
	}

	defer w.complete(op, nil)

	models, err := w.models(work)

	status := w.status(ctx, session)
	if err == codex.ErrReconnect && status.State == codex.Declined {
		err = codex.ErrDeclined
	}

	status.Error = cmp.Or(status.Error, accountError(err))
	status.Models = models

	return status, nil
}

func (w *webAccounts) status(ctx context.Context, session string) api.ChatGPTStatus {
	// Read the attempt first. If it has ended, this poll must already see
	// its result in the vault.
	var view api.ChatGPTStatus

	w.mu.Lock()

	if op := w.active; op != nil && op.session == session && op.attempt.ID != "" {
		attempt := op.attempt
		if op.decided || !time.Now().Before(attempt.ExpiresAt) {
			attempt.URL, attempt.Candidate = "", ""
		}

		view.Attempt = &attempt
	}

	if session == w.lastSession {
		view.Error = w.lastError
	}

	w.mu.Unlock()

	account, err := w.app.accounts.Status(ctx)
	if err == nil && account.State == codex.Disconnected {
		var current codex.Registration

		current, err = w.app.accounts.Current(ctx)
		if current.ClientID != "" {
			account.Label = current.Label()
		}
	}

	if err != nil {
		return api.ChatGPTStatus{State: codex.Disconnected, Error: codex.ErrUnavailable.Error()}
	}

	view.State, view.Label, view.Registered = account.State, account.Label, account.Label != ""
	if account.InvalidClient {
		view.Error = cmp.Or(view.Error, codex.ErrInvalidClient.Error())
	}

	return view
}

func (w *webAccounts) models(ctx context.Context) ([]api.AccountModel, error) {
	ref, err := w.app.accounts.Connection(ctx)
	if err != nil {
		return nil, err
	}

	if ref == "" {
		return nil, codex.ErrReconnect
	}

	models, err := w.app.accounts.Models(ctx, ref)
	if err != nil {
		return nil, err
	}

	list := make([]api.AccountModel, len(models))
	for i, m := range models {
		list[i] = api.AccountModel(m)
	}

	return list, nil
}

func (w *webAccounts) begin(ctx context.Context, op *webOperation, change bool) error {
	if _, err := w.app.checkedAccountCall(ctx); err != nil {
		return codex.ErrNotSent
	}

	current, err := w.app.accounts.Current(ctx)
	if err != nil {
		return err
	}

	host, err := w.app.accounts.HostID(ctx)
	if err != nil {
		return err
	}

	client := current.ClientID
	if change {
		client = ""
	}

	login, err := codex.BeginLogin(ctx, 0, host, client)
	if err != nil {
		return err
	}

	expires, _ := ctx.Deadline()

	w.mu.Lock()
	op.attempt = api.SignInAttempt{ID: rand.Text(), URL: login.URL, ExpiresAt: expires}
	w.mu.Unlock()

	go func() {
		err := w.exchange(ctx, op, login, change && current.ClientID != "")
		w.complete(op, err)
	}()

	return nil
}

func (w *webAccounts) exchange(ctx context.Context, op *webOperation, login *codex.Login, confirm bool) error {
	exchange, err := login.Wait()

	w.mu.Lock()
	op.attempt.URL = ""
	w.mu.Unlock()

	if err != nil {
		return err
	}

	if err := w.checkSession(ctx, op); err != nil {
		return err
	}

	candidate, err := w.app.accounts.Enroll(ctx, exchange, confirm)
	if err != nil {
		return err
	}

	if confirm {
		if err := w.checkSession(ctx, op); err != nil {
			if w.app.accounts.Discard(ctx, candidate) != nil {
				return codex.ErrUnusedGrant
			}

			return err
		}

		w.mu.Lock()
		op.attempt.Candidate = candidate.Registration.Label()
		w.mu.Unlock()

		select {
		case <-ctx.Done():
		case <-op.confirm:
		}
	}

	w.mu.Lock()
	op.decided = true
	w.mu.Unlock()

	if err := w.checkSession(ctx, op); err != nil {
		if w.app.accounts.Discard(ctx, candidate) != nil {
			return codex.ErrUnusedGrant
		}

		return err
	}

	return w.app.accounts.Activate(ctx, candidate)
}

// Changing the CAVU user also ends browser sessions, outside the server.
func (w *webAccounts) checkSession(ctx context.Context, op *webOperation) error {
	expiry, ok, err := w.app.store.SessionExpiry(ctx, op.session)
	if err != nil {
		return err
	}

	if !ok || !time.Now().Before(expiry) {
		return context.Canceled
	}

	return ctx.Err()
}

func (w *webAccounts) decide(ctx context.Context, session string, in api.ChatGPTAction) (api.ChatGPTStatus, error) {
	w.mu.Lock()

	op := w.active
	if w.closed || op == nil || op.session != session || op.attempt.ID != in.Attempt || op.decided ||
		!time.Now().Before(op.attempt.ExpiresAt) || (in.Action == "confirm" && op.attempt.Candidate == "") {
		w.mu.Unlock()

		return api.ChatGPTStatus{}, api.ErrAccountConflict
	}

	op.decided = true
	if in.Action == "confirm" {
		close(op.confirm)
	} else {
		op.cancel()
	}

	w.mu.Unlock()

	select {
	case <-ctx.Done():
		return api.ChatGPTStatus{}, api.ErrAccountConflict
	case <-op.done:
		return w.status(ctx, session), nil
	}
}

func (w *webAccounts) complete(op *webOperation, err error) {
	op.cancel()

	w.mu.Lock()
	defer w.mu.Unlock()

	w.lastSession, w.lastError = op.session, accountError(err)
	w.active = nil

	close(op.done)
}

func (w *webAccounts) EndSession(session string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.active != nil && w.active.session == session {
		w.active.cancel()
	}
}

func (w *webAccounts) stop() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true
	if w.active == nil {
		return nil
	}

	w.active.cancel()

	return w.active.done
}

// A helper or runtime error can include credentials. Return only known text.
func accountError(err error) string {
	switch {
	case errors.Is(err, codex.ErrRevocationIncomplete):
		return codex.ErrRevocationIncomplete.Error()
	case err == nil, errors.Is(err, context.Canceled):
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "The ChatGPT request timed out, try again"
	}

	for _, safe := range []error{
		codex.ErrInvalidClient, codex.ErrNotSent,
		codex.ErrAccountChanged, codex.ErrPendingIdentity, codex.ErrDeclined, codex.ErrReconnect, codex.ErrUnusedGrant,
	} {
		if errors.Is(err, safe) {
			return safe.Error()
		}
	}

	return codex.ErrUnavailable.Error()
}
