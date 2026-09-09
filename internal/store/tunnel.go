package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"github.com/google/uuid"
)

func (s *Store) migrateTunnelSecret() error {
	rows, err := s.db.Query(`PRAGMA table_info(tunnels)`)
	if err != nil {
		return err
	}
	columns := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !columns["secret"] {
		if _, err := s.db.Exec(`ALTER TABLE tunnels ADD COLUMN secret TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(4,?)`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func randomTunnelSecret() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (s *Store) CreateTunnel(projectID, mountID, lunaID, processID string, targetPort int, expiresAt time.Time) (*Tunnel, error) {
	secret, err := randomTunnelSecret()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	t := &Tunnel{ID: "tun_" + uuid.NewString(), Secret: secret, ProjectID: projectID, MountID: mountID, LunaID: lunaID, ProcessID: processID, TargetPort: targetPort, CreatedAt: now, ExpiresAt: expiresAt.UTC()}
	_, err = s.db.Exec(`INSERT INTO tunnels(id,secret_hash,secret,project_id,mount_id,luna_id,process_id,target_port,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, t.ID, HashSecret(secret), secret, projectID, mountID, lunaID, processID, targetPort, t.CreatedAt.Format(time.RFC3339Nano), t.ExpiresAt.Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	return t, nil
}

func scanTunnel(scanner interface{ Scan(...any) error }) (*Tunnel, error) {
	var t Tunnel
	var created, expires, closed, accessed string
	if err := scanner.Scan(&t.ID, &t.Secret, &t.ProjectID, &t.MountID, &t.LunaID, &t.ProcessID, &t.TargetPort, &created, &expires, &closed, &accessed, &t.RequestCount); err != nil {
		return nil, err
	}
	t.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	t.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expires)
	if closed != "" {
		v, _ := time.Parse(time.RFC3339Nano, closed)
		t.ClosedAt = &v
	}
	if accessed != "" {
		v, _ := time.Parse(time.RFC3339Nano, accessed)
		t.LastAccessedAt = &v
	}
	return &t, nil
}

const tunnelSelect = `SELECT id,secret,project_id,mount_id,luna_id,process_id,target_port,created_at,expires_at,closed_at,last_accessed_at,request_count FROM tunnels`

func (s *Store) GetTunnel(id string) (*Tunnel, error) {
	return scanTunnel(s.db.QueryRow(tunnelSelect+` WHERE id=?`, id))
}

func (s *Store) GetTunnelBySecret(secret string) (*Tunnel, error) {
	if secret == "" {
		return nil, sql.ErrNoRows
	}
	return scanTunnel(s.db.QueryRow(tunnelSelect+` WHERE secret_hash=?`, HashSecret(secret)))
}

func (s *Store) ListTunnels(projectID string) ([]Tunnel, error) {
	rows, err := s.db.Query(tunnelSelect+` WHERE project_id=? ORDER BY created_at DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tunnel
	for rows.Next() {
		t, err := scanTunnel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *Store) CloseTunnel(id string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.Exec(`UPDATE tunnels SET closed_at=? WHERE id=? AND closed_at=''`, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetTunnel(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CloseTunnelsForProcess(projectID, mountID, processID string) error {
	_, err := s.db.Exec(`UPDATE tunnels SET closed_at=? WHERE project_id=? AND mount_id=? AND process_id=? AND closed_at=''`, time.Now().UTC().Format(time.RFC3339Nano), projectID, mountID, processID)
	return err
}

func (s *Store) CloseTunnelsForMount(mountID string) error {
	_, err := s.db.Exec(`UPDATE tunnels SET closed_at=? WHERE mount_id=? AND closed_at=''`, time.Now().UTC().Format(time.RFC3339Nano), mountID)
	return err
}

func (s *Store) CloseTunnelsForLuna(lunaID string) error {
	_, err := s.db.Exec(`UPDATE tunnels SET closed_at=? WHERE luna_id=? AND closed_at=''`, time.Now().UTC().Format(time.RFC3339Nano), lunaID)
	return err
}

func (s *Store) TouchTunnel(id string) error {
	_, err := s.db.Exec(`UPDATE tunnels SET last_accessed_at=?,request_count=request_count+1 WHERE id=?`, time.Now().UTC().Format(time.RFC3339Nano), id)
	return err
}

func (t *Tunnel) Active(now time.Time) bool {
	return t != nil && t.ClosedAt == nil && t.ExpiresAt.After(now.UTC())
}

func (s *Store) DeleteExpiredTunnels(before time.Time) error {
	_, err := s.db.Exec(`DELETE FROM tunnels WHERE expires_at<? OR closed_at<>''`, before.UTC().Format(time.RFC3339Nano))
	return err
}

var ErrTunnelInactive = errors.New("tunnel is inactive")
