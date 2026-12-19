package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/sandbox"
)

func init() {
	if marker, err := os.Stat(proc.SandboxMarker); err == nil && marker.Mode().IsRegular() {
		commands[sandbox.AccountHelper] = command{
			internal: true,
			summary:  "perform one private account operation",
			run: func(ctx context.Context, args []string, stdin io.Reader, stdout, _ io.Writer) error {
				if len(args) != 0 {
					return exitError{code: 2}
				}

				return serveAccount(ctx, stdin, stdout, codex.AccountOperation)
			},
		}
	}
}

// The wire carries only known outcomes. Error text can contain credentials.
type accountResult struct {
	Status string
	Reply  *codex.AccountReply `json:",omitempty"`
}

func serveAccount(ctx context.Context, stdin io.Reader, stdout io.Writer, perform codex.AccountCall) error {
	data, err := io.ReadAll(io.LimitReader(stdin, sandbox.AccountMessageLimit+1))
	if err != nil || len(data) > sandbox.AccountMessageLimit {
		return exitError{code: 1}
	}

	var req codex.AccountRequest
	if json.Unmarshal(data, &req) != nil {
		return exitError{code: 1}
	}

	switch req.Operation {
	case codex.ExchangeCode, codex.ListModels, codex.Renew, codex.Revoke, codex.VerifyPending:
	default:
		return exitError{code: 1}
	}

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	reply, err := perform(ctx, req)
	result := accountResult{Status: "unavailable"}

	switch {
	case err == nil:
		result = accountResult{Status: "ok", Reply: &reply}
	case errors.Is(err, codex.ErrPendingIdentity):
		result = accountResult{Status: "pending-identity", Reply: &reply}
	case errors.Is(err, codex.ErrInvalidClient):
		result.Status = "invalid-client"
	case errors.Is(err, codex.ErrRejectedToken):
		result.Status = "rejected-token"
	case errors.Is(err, codex.ErrRetryRenewal):
		result.Status = "retry-renewal"
	case errors.Is(err, codex.ErrReconnect):
		result.Status = "reconnect"
	case errors.Is(err, codex.ErrDeclined):
		result.Status = "declined"
	case errors.Is(err, codex.ErrAccountChanged):
		result.Status = "changed"
	}

	buf, err := json.Marshal(result)
	if err != nil || len(buf) > sandbox.AccountMessageLimit {
		return exitError{code: 1}
	}

	if n, err := stdout.Write(buf); err != nil || n != len(buf) {
		return exitError{code: 1}
	}

	return nil
}

func accountHelper(rt sandbox.Runtime, image, instanceID string) codex.AccountCall {
	return func(ctx context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		data, err := json.Marshal(req)
		if err != nil {
			return codex.AccountReply{}, codex.ErrNotSent
		}

		buf, err := rt.Account(ctx, image, instanceID, data)
		if err != nil {
			if errors.Is(err, sandbox.ErrAccountNotSent) {
				return codex.AccountReply{}, errors.Join(codex.ErrNotSent, err)
			}

			return codex.AccountReply{}, errors.Join(codex.ErrUnavailable, err)
		}

		return accountReply(buf)
	}
}

func accountReply(buf []byte) (codex.AccountReply, error) {
	var result accountResult
	if json.Unmarshal(buf, &result) == nil {
		switch result.Status {
		case "ok":
			if result.Reply != nil {
				return *result.Reply, nil
			}
		case "pending-identity":
			if result.Reply != nil {
				return *result.Reply, codex.ErrPendingIdentity
			}
		case "invalid-client":
			return codex.AccountReply{}, codex.ErrInvalidClient
		case "rejected-token":
			return codex.AccountReply{}, codex.ErrRejectedToken
		case "retry-renewal":
			return codex.AccountReply{}, codex.ErrRetryRenewal
		case "reconnect":
			return codex.AccountReply{}, codex.ErrReconnect
		case "declined":
			return codex.AccountReply{}, codex.ErrDeclined
		case "changed":
			return codex.AccountReply{}, codex.ErrAccountChanged
		}
	}

	return codex.AccountReply{}, codex.ErrUnavailable
}
