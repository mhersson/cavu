package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
)

// settingsDB is the connection or transaction that owns the settings write.
type settingsDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// SettingsUpdate groups a checked change to settings with sealed secrets and
// named forge credentials. A nil secret deletes it. Each removal maps a
// credential name to the prefix of its secrets.
type SettingsUpdate struct {
	Apply             func(current map[string]string) (map[string]string, error)
	Secrets           map[string][]byte
	Credentials       []Credential
	RemoveCredentials map[string]string
}

// UpdateSettings reads the current values under the write lock, so two
// concurrent changes cannot each validate against the other's old values.
func (s *Store) UpdateSettings(ctx context.Context, update SettingsUpdate) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("update settings: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if update.Apply != nil {
		current, err := readSettings(ctx, tx, `SELECT key, value FROM settings`)
		if err != nil {
			return err
		}

		next, err := update.Apply(maps.Clone(current))
		if err != nil {
			return err
		}

		for k, v := range next {
			if old, ok := current[k]; !ok || old != v {
				if err := setSetting(ctx, tx, k, v); err != nil {
					return err
				}
			}
		}

		// Initial setup may save a credential before selecting a mode.
		// A Codex default must never classify an unbound Claude secret.
		if next["endpoint_mode"] != "" && next["harness"] != "codex" {
			if _, err := tx.ExecContext(ctx, `UPDATE secrets SET endpoint_mode = ?
				WHERE name = 'endpoint_credential' AND endpoint_mode = ''`, next["endpoint_mode"]); err != nil {
				return fmt.Errorf("bind endpoint credential: %w", err)
			}
		}
	}

	for name, sealed := range update.Secrets {
		if sealed == nil {
			if err := deleteSecret(ctx, tx, name); err != nil {
				return err
			}
		} else if err := putSecret(ctx, tx, name, sealed); err != nil {
			return err
		}
	}

	for _, c := range update.Credentials {
		if err := putCredential(ctx, tx, c); err != nil {
			return err
		}
	}

	for name, prefix := range update.RemoveCredentials {
		if err := removeCredential(ctx, tx, name, prefix); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("update settings: %w", err)
	}

	return nil
}

// Setting returns the value for key; false when unset.
func (s *Store) Setting(ctx context.Context, key string) (string, bool, error) {
	var v string

	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("read setting: %w", err)
	}

	return v, true, nil
}

// SetSetting stores value under key, replacing any previous value.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	if key == "endpoint_mode" {
		return s.UpdateSettings(ctx, SettingsUpdate{Apply: func(current map[string]string) (map[string]string, error) {
			current[key] = value

			return current, nil
		}})
	}

	return setSetting(ctx, s.db, key, value)
}

func setSetting(ctx context.Context, db settingsDB, key, value string) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
		return fmt.Errorf("write setting: %w", err)
	}

	return nil
}

// Settings returns every setting.
func (s *Store) Settings(ctx context.Context) (map[string]string, error) {
	return readSettings(ctx, s.db, `SELECT key, value FROM settings`)
}

func readSettings(ctx context.Context, db settingsDB, query string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list settings: %w", err)
	}
	defer rows.Close()

	out := map[string]string{}

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("list settings: %w", err)
		}

		out[k] = v
	}

	return out, rows.Err()
}
