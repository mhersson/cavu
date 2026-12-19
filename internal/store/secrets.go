package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// RegistrationPrefix reserves credentials whose rotation the application owns.
const RegistrationPrefix = "registration."

var ErrRegistration = errors.New("use the account login and logout commands to manage a registration")

// ReplaceRegistration compares the sealed record itself, including its random
// nonce. Only the first writer may rotate a given revision.
func (s *Store) ReplaceRegistration(ctx context.Context, name string, previous, sealed []byte) error {
	key := RegistrationPrefix + name
	query := `UPDATE secrets SET sealed = ?2 WHERE name = ?1 AND sealed = ?3`

	args := []any{key, sealed, previous}
	if previous == nil {
		query = `INSERT INTO secrets (name, sealed) VALUES (?1, ?2) ON CONFLICT(name) DO NOTHING`
		args = args[:2]
	}

	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("save registration: %w", err)
	}

	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("save registration: %w", err)
	}

	if n == 0 {
		return ErrConflict
	}

	return nil
}

// PutSecret stores the sealed bytes under name verbatim, replacing any previous value.
func (s *Store) PutSecret(ctx context.Context, name string, sealed []byte) error {
	return putSecret(ctx, s.db, name, sealed)
}

func putSecret(ctx context.Context, db settingsDB, name string, sealed []byte) error {
	if strings.HasPrefix(name, RegistrationPrefix) {
		return ErrRegistration
	}

	if sealed == nil {
		sealed = []byte{}
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO secrets (name, sealed, endpoint_mode)
		VALUES (?1, ?2, CASE WHEN ?1 = 'endpoint_credential' THEN COALESCE(
			(SELECT value FROM settings WHERE key = CASE WHEN (SELECT value FROM settings WHERE key = 'harness') = 'codex'
				THEN 'claude_endpoint_mode' ELSE 'endpoint_mode' END), '') ELSE '' END)
		ON CONFLICT(name) DO UPDATE SET sealed = excluded.sealed, endpoint_mode = excluded.endpoint_mode`, name, sealed); err != nil {
		return fmt.Errorf("write secret: %w", err)
	}

	return nil
}

// EndpointCredentialMode reports whether the saved credential fits the
// selected Claude Code mode without loading the credential itself.
func (s *Store) EndpointCredentialMode(ctx context.Context) (string, error) {
	var mode string

	err := s.db.QueryRowContext(ctx, "SELECT endpoint_mode FROM secrets WHERE name = 'endpoint_credential'").Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	return mode, err
}

// Secret returns the sealed bytes for name; false when unset.
func (s *Store) Secret(ctx context.Context, name string) ([]byte, bool, error) {
	return s.SecretForMode(ctx, name, "")
}

// SecretForMode reads the bytes and their mode together. A plain vault read
// for redaction does not use the credential and passes an empty mode.
func (s *Store) SecretForMode(ctx context.Context, name, mode string) ([]byte, bool, error) {
	var (
		b     []byte
		bound string
	)

	err := s.db.QueryRowContext(ctx, `SELECT sealed, endpoint_mode FROM secrets WHERE name = ?`, name).Scan(&b, &bound)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("read secret: %w", err)
	}

	if mode != "" && mode != bound {
		return nil, false, fmt.Errorf("endpoint_credential is incompatible with %s mode, select that mode and supply a matching credential before retrying", mode)
	}

	return b, true, nil
}

// DeleteSecret removes the secret name; an unknown name is a no-op.
func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	return deleteSecret(ctx, s.db, name)
}

func deleteSecret(ctx context.Context, db settingsDB, name string) error {
	if strings.HasPrefix(name, RegistrationPrefix) {
		return ErrRegistration
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM secrets WHERE name = ?`, name); err != nil {
		return fmt.Errorf("delete secret: %w", err)
	}

	return nil
}

// SecretNames returns the names of all stored secrets, sorted.
func (s *Store) SecretNames(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM secrets ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list secrets: %w", err)
	}
	defer rows.Close()

	var out []string

	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("list secrets: %w", err)
		}

		out = append(out, n)
	}

	return out, rows.Err()
}
