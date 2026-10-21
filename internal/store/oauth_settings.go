package store

import (
	"context"
	"encoding/json"
	"time"
)

// OAuthSettings controls the hosts permitted for client callbacks and browser
// origins. An empty list permits no hosts.
type OAuthSettings struct {
	AllowedHosts []string `json:"allowed_hosts"`
}

// DefaultOAuthSettings preserves the callback hosts used before settings were
// configurable. Each call returns independent slices.
func DefaultOAuthSettings() OAuthSettings {
	return OAuthSettings{
		AllowedHosts: []string{
			"localhost", "127.0.0.1", "::1",
			"chatgpt.com", "*.chatgpt.com",
			"chat.openai.com", "*.chat.openai.com",
		},
	}
}

func (s *Store) migrateOAuthSettings() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS oauth_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		settings_json TEXT NOT NULL
	)`); err != nil {
		return err
	}
	defaults, err := json.Marshal(DefaultOAuthSettings())
	if err != nil {
		return err
	}
	// A saved empty list is a policy, not a request to restore defaults.
	if _, err := tx.Exec(`INSERT OR IGNORE INTO oauth_settings(id,settings_json) VALUES(1,?)`, defaults); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(12,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetOAuthSettings(ctx context.Context) (OAuthSettings, error) {
	var raw []byte
	if err := s.db.QueryRowContext(ctx, `SELECT settings_json FROM oauth_settings WHERE id=1`).Scan(&raw); err != nil {
		return OAuthSettings{}, err
	}
	var value OAuthSettings
	if err := json.Unmarshal(raw, &value); err != nil {
		return OAuthSettings{}, err
	}
	return nonNilOAuthSettings(value), nil
}

// SetOAuthSettings saves the policy atomically. Callers validate policy
// syntax before storing; this layer only handles persistence.
func (s *Store) SetOAuthSettings(ctx context.Context, value OAuthSettings) error {
	raw, err := json.Marshal(nonNilOAuthSettings(value))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO oauth_settings(id,settings_json) VALUES(1,?)
		ON CONFLICT(id) DO UPDATE SET settings_json=excluded.settings_json`, raw)
	return err
}

func nonNilOAuthSettings(value OAuthSettings) OAuthSettings {
	if value.AllowedHosts == nil {
		value.AllowedHosts = []string{}
	}
	return value
}
