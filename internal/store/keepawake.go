package store

import (
	"database/sql"
	"errors"
	"time"
)

var (
	ErrInvalidKeepAwakeMode = errors.New("keep-awake mode must be off, system, or display")
	ErrLunaRevoked          = errors.New("luna is revoked")
)

func (s *Store) migrateLunaKeepAwake() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`PRAGMA table_info(lunas)`)
	if err != nil {
		return err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !columns["keep_awake_mode"] {
		if _, err := tx.Exec(`ALTER TABLE lunas ADD COLUMN keep_awake_mode TEXT NOT NULL DEFAULT 'display'`); err != nil {
			return err
		}
	}
	if !columns["keep_awake_revision"] {
		if _, err := tx.Exec(`ALTER TABLE lunas ADD COLUMN keep_awake_revision INTEGER NOT NULL DEFAULT 1`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(11,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

// SetLunaKeepAwake records the desired policy before delivery to the device.
// Every request advances the revision so retrying the same mode can reacquire
// an assertion that failed or ended unexpectedly.
func (s *Store) SetLunaKeepAwake(id, mode string) (*Luna, error) {
	switch mode {
	case "off", "system", "display":
	default:
		return nil, ErrInvalidKeepAwakeMode
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var l Luna
	var revoked int
	var seen string
	err = tx.QueryRow(`UPDATE lunas SET keep_awake_mode=?,keep_awake_revision=keep_awake_revision+1
		WHERE id=? AND revoked=0
		RETURNING id,name,public_key,version,os,arch,revoked,last_seen,keep_awake_mode,keep_awake_revision`, mode, id).
		Scan(&l.ID, &l.Name, &l.PublicKey, &l.Version, &l.OS, &l.Arch, &revoked, &seen, &l.KeepAwakeMode, &l.KeepAwakeRevision)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.QueryRow(`SELECT revoked FROM lunas WHERE id=?`, id).Scan(&revoked); err != nil {
			return nil, err
		}
		return nil, ErrLunaRevoked
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	l.Revoked = revoked != 0
	if seen != "" {
		l.LastSeen, _ = time.Parse(time.RFC3339Nano, seen)
	}
	return &l, nil
}
