package store

import "context"

// LegacyAgentSettings returns the settings saved at upgrade for untagged runs.
func (s *Store) LegacyAgentSettings(ctx context.Context) (map[string]string, error) {
	return readSettings(ctx, s.db, `SELECT key, value FROM legacy_agent_settings`)
}
