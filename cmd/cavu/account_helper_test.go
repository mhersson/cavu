package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/sandbox"
)

func TestAccountHelperOnlyInImage(t *testing.T) {
	if _, err := os.Stat(proc.SandboxMarker); err != nil {
		assert.NotContains(t, commands, sandbox.AccountHelper)
	} else {
		assert.True(t, commands[sandbox.AccountHelper].internal)
	}
}

func TestAccountPrivateProtocol(t *testing.T) {
	req := codex.AccountRequest{Operation: codex.Renew, Tokens: codex.Tokens{Refresh: "old"}}
	buf, err := json.Marshal(req)
	require.NoError(t, err)

	want := codex.AccountReply{Tokens: codex.Tokens{Refresh: "replacement"}}

	for _, outcome := range []error{nil, codex.ErrInvalidClient, codex.ErrDeclined, codex.ErrAccountChanged, codex.ErrReconnect, codex.ErrUnavailable, codex.ErrRetryRenewal} {
		var out bytes.Buffer

		err := serveAccount(t.Context(), bytes.NewReader(buf), &out, func(ctx context.Context, got codex.AccountRequest) (codex.AccountReply, error) {
			_, bounded := ctx.Deadline()
			assert.True(t, bounded)
			assert.Equal(t, req, got)

			if outcome == nil {
				return want, nil
			}

			return want, errors.Join(outcome, errors.New("private diagnostic"))
		})
		require.NoError(t, err)

		got, err := accountReply(out.Bytes())
		if outcome == nil {
			require.NoError(t, err)
			assert.Equal(t, want, got)

			continue
		}

		require.ErrorIs(t, err, outcome)
		assert.Empty(t, got)
		assert.NotContains(t, out.String(), want.Tokens.Refresh)
		assert.NotContains(t, out.String(), "private diagnostic")
		assert.NotContains(t, err.Error(), "private diagnostic")
	}
}

func TestAccountHelperCatalogRejection(t *testing.T) {
	req := codex.AccountRequest{Operation: codex.ListModels, Tokens: codex.Tokens{Access: "catalog-token"}}
	buf, err := json.Marshal(req)
	require.NoError(t, err)

	var out bytes.Buffer

	err = serveAccount(t.Context(), bytes.NewReader(buf), &out, func(_ context.Context, got codex.AccountRequest) (codex.AccountReply, error) {
		require.Equal(t, req, got)

		return codex.AccountReply{Tokens: got.Tokens}, errors.Join(codex.ErrRejectedToken, errors.New(got.Tokens.Access))
	})
	require.NoError(t, err)
	assert.NotContains(t, out.String(), req.Tokens.Access)

	reply, err := accountReply(out.Bytes())
	require.ErrorIs(t, err, codex.ErrRejectedToken)
	assert.Empty(t, reply)
}

func TestAccountHelperPreflightFailure(t *testing.T) {
	call := accountHelper(sandbox.Runtime{}, "test", "0123456789abcdef")
	for _, tokens := range []codex.Tokens{
		{Refresh: "old"},
		{Refresh: "old", ExpiresAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		reply, err := call(t.Context(), codex.AccountRequest{Operation: codex.Renew, Tokens: tokens})
		require.ErrorIs(t, err, codex.ErrNotSent)
		require.NotErrorIs(t, err, codex.ErrUnavailable)
		assert.Empty(t, reply)
		assert.NotContains(t, err.Error(), tokens.Refresh)
	}
}

func TestAccountHelperPendingIdentity(t *testing.T) {
	replacement := codex.AccountReply{Tokens: codex.Tokens{Refresh: "replacement", ID: "unverified"}}
	req := codex.AccountRequest{Operation: codex.Renew, Tokens: codex.Tokens{Refresh: "old"}}

	for _, outcome := range []error{codex.ErrPendingIdentity, nil} {
		buf, err := json.Marshal(req)
		require.NoError(t, err)

		var out bytes.Buffer

		err = serveAccount(t.Context(), bytes.NewReader(buf), &out, func(ctx context.Context, got codex.AccountRequest) (codex.AccountReply, error) {
			assert.Equal(t, req, got)

			if outcome != nil {
				return replacement, errors.Join(outcome, errors.New("private diagnostic"))
			}

			return replacement, nil
		})
		require.NoError(t, err)
		assert.NotContains(t, out.String(), "private diagnostic")

		reply, err := accountReply(out.Bytes())
		require.ErrorIs(t, err, outcome)
		assert.Equal(t, replacement, reply)

		req = codex.AccountRequest{Operation: codex.VerifyPending, Tokens: reply.Tokens}
	}
}

func TestAccountPrivateProtocolFailsClosed(t *testing.T) {
	const request = `{"Operation":"refresh"}`

	for _, data := range []string{"", "null", "{}", `{"Operation":"unknown"}`, request + request, request + strings.Repeat(" ", sandbox.AccountMessageLimit)} {
		var out bytes.Buffer

		err := serveAccount(t.Context(), strings.NewReader(data), &out, func(context.Context, codex.AccountRequest) (codex.AccountReply, error) {
			t.Fatal("invalid request reached the provider")

			return codex.AccountReply{}, nil
		})
		require.Error(t, err)
		assert.Empty(t, out.Bytes())
	}

	var out bytes.Buffer

	err := serveAccount(t.Context(), strings.NewReader(request), &out, func(context.Context, codex.AccountRequest) (codex.AccountReply, error) {
		return codex.AccountReply{Tokens: codex.Tokens{Access: strings.Repeat("x", sandbox.AccountMessageLimit)}}, nil
	})
	require.Error(t, err)
	assert.Empty(t, out.Bytes())

	for _, data := range []string{"", "null", "{}", `{"Status":"ok"}`, `{"Status":"pending-identity"}`, `{"Status":"diagnostic"}`, `{"Status":"ok","Reply":{}}{}`} {
		got, err := accountReply([]byte(data))
		require.ErrorIs(t, err, codex.ErrUnavailable)
		assert.Empty(t, got)
	}
}
