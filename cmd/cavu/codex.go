package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/sandbox"
)

func init() {
	commands["codex"] = command{
		summary: "codex login | status | logout: connect a ChatGPT account, inspect it or sign out",
		run:     runCodex,
	}
}

type accountRuntime interface {
	accountCall(image, instanceID string) codex.AccountCall
}

func (r hostRuntime) accountCall(image, instanceID string) codex.AccountCall {
	return accountHelper(r.Runtime, image, instanceID)
}

// Account operations always use this binary's checked image, including
// when a replay runs on an image chosen by the operator.
func (a *app) checkedAccountCall(ctx context.Context) (codex.AccountCall, error) {
	if a.held == nil {
		return nil, errors.New("ChatGPT authorization requires the runtime lock")
	}

	rt, err := a.runtime(ctx)
	if err != nil {
		return nil, err
	}

	if err := a.checkImage(ctx, rt); err != nil {
		return nil, err
	}

	helper, ok := rt.(accountRuntime)
	if !ok {
		return nil, codex.ErrUnavailable
	}

	return helper.accountCall(sandbox.ImageName(version), a.instanceID), nil
}

func (a *app) accountOperation(ctx context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
	call, err := a.checkedAccountCall(ctx)
	if err != nil {
		return codex.AccountReply{}, codex.ErrNotSent
	}

	return call(ctx, req)
}

func runCodex(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	f := newVerbFlags("cavu codex login [--port PORT] [--new-account] | status [--models] | logout [--data-dir DIR]", stderr)
	if len(args) == 0 {
		return f.usageError()
	}

	var (
		port          int
		fresh, models bool
	)

	switch args[0] {
	case "login":
		f.IntVar(&port, "port", 0, "loopback callback port (default: choose a free port)")
		f.BoolVar(&fresh, "new-account", false, "register a new account instead of reconnecting")
	case "status":
		f.BoolVar(&models, "models", false, "list the models available to the connected account")
	case "logout":
	default:
		return f.helpOr(args)
	}

	if _, err := f.parse(args[1:], 0); err != nil {
		return err
	}

	if port < 0 || port > 65535 {
		return f.usageError()
	}

	a, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer a.close()

	if args[0] != "status" || models {
		if err := a.lock(roleVerb); a.serverHolds(err) {
			return errors.New("stop the running CAVU server before managing the ChatGPT connection here")
		} else if err != nil {
			return err
		}
	}

	switch args[0] {
	case "login":
		if _, err := a.checkedAccountCall(ctx); err != nil {
			return err
		}

		if err := signIn(ctx, a.accounts, port, fresh, stdin, stdout); err != nil {
			return err
		}
	case "logout":
		if err := a.accounts.Logout(ctx); err != nil {
			if errors.Is(err, codex.ErrRevocationIncomplete) {
				return codex.ErrRevocationIncomplete
			}

			return err
		}
	}

	status, err := a.accounts.Status(ctx)
	if err != nil {
		return err
	}

	if status.InvalidClient {
		return codex.ErrInvalidClient
	}

	if !models {
		_, err = fmt.Fprintln(stdout, strings.TrimSpace(status.State+" "+status.Label))

		return err
	}

	ref, err := a.accounts.Connection(ctx)
	if err != nil {
		return err
	}

	if ref == "" {
		if status.State == codex.Declined {
			return codex.ErrDeclined
		}

		return codex.ErrReconnect
	}

	if _, err := a.checkedAccountCall(ctx); err != nil {
		return err
	}

	list, err := a.accounts.Models(ctx, ref)
	if err != nil {
		return err
	}

	status, err = a.accounts.Status(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintln(stdout, strings.TrimSpace(status.State+" "+status.Label))

	for _, m := range list {
		fmt.Fprintln(stdout, m.ID)
	}

	return nil
}

func signIn(ctx context.Context, accounts *codex.Accounts, port int, fresh bool, stdin io.Reader, stdout io.Writer) error {
	current, err := accounts.Current(ctx)
	if err != nil {
		return err
	}

	host, err := accounts.HostID(ctx)
	if err != nil {
		return err
	}

	client := current.ClientID
	if fresh {
		client = ""
	}

	login, err := codex.BeginLogin(ctx, port, host, client)
	if err != nil {
		return err
	}
	defer login.Close()

	if _, err := fmt.Fprintln(stdout, "Continue with ChatGPT in your browser. Keep this address private.\n"+login.URL); err != nil {
		return err
	}

	exchange, err := login.Wait()
	if err != nil {
		return err
	}

	candidate, err := accounts.Enroll(ctx, exchange, client == "")
	if err != nil {
		return err
	}

	if current.ClientID != "" && fresh {
		_, err = fmt.Fprintf(stdout, "Replace %s with %s? Type switch to confirm.\n", current.Label(), candidate.Registration.Label())
		if err != nil || !confirmSwitch(ctx, stdin) {
			if accounts.Discard(ctx, candidate) != nil {
				return errors.New("account switch cancelled, check connected apps in ChatGPT to revoke the unused grant")
			}

			return errors.New("account switch cancelled")
		}
	}

	return accounts.Activate(ctx, candidate)
}

func confirmSwitch(parent context.Context, stdin io.Reader) bool {
	if stdin == nil || parent.Err() != nil {
		return false
	}

	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()

	result := make(chan bool, 1)

	go func() {
		answer, err := bufio.NewReader(io.LimitReader(stdin, 33)).ReadString('\n')
		result <- (err == nil || errors.Is(err, io.EOF)) && len(answer) <= 32 && strings.TrimSpace(answer) == "switch"
	}()

	select {
	case <-ctx.Done():
		return false
	case ok := <-result:
		return ok
	}
}
