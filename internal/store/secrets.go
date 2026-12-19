package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PutSecret stores the sealed bytes under name verbatim, replacing any previous value.
func (s *Store) PutSecret(ctx context.Context, name string, sealed []byte) error {
	return putSecret(ctx, s.db, name, sealed)
}

func putSecret(ctx context.Context, db settingsDB, name string, sealed []byte) error {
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
