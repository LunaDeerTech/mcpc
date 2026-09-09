package store

import (
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

var ErrLunaHasMounts = errors.New("luna has project mounts")

type Luna struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	PublicKey string    `json:"public_key,omitempty"`
	Version   string    `json:"version,omitempty"`
	OS        string    `json:"os,omitempty"`
	Arch      string    `json:"arch,omitempty"`
	Revoked   bool      `json:"revoked"`
	LastSeen  time.Time `json:"last_seen,omitempty"`
}

type Project struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

type Mount struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	LunaID      string `json:"luna_id"`
	LunaName    string `json:"luna_name"`
	Alias       string `json:"alias"`
	Description string `json:"description"`
	Path        string `json:"path"`
	CanRead     bool   `json:"read"`
	CanWrite    bool   `json:"write"`
	CanExec     bool   `json:"execute"`
	CanHTTP     bool   `json:"http_fetch"`
	CanTunnel   bool   `json:"tunnel"`
}

type Tunnel struct {
	ID             string     `json:"id"`
	Secret         string     `json:"-"`
	ProjectID      string     `json:"project_id"`
	MountID        string     `json:"mount_id"`
	LunaID         string     `json:"luna_id"`
	ProcessID      string     `json:"process_id"`
	TargetPort     int        `json:"target_port"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	ClosedAt       *time.Time `json:"closed_at,omitempty"`
	LastAccessedAt *time.Time `json:"last_accessed_at,omitempty"`
	RequestCount   int64      `json:"request_count"`
}

type Enrollment struct {
	Luna  Luna   `json:"luna"`
	Token string `json:"token"`
}

func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("database path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=NORMAL",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateTunnelSecret(); err != nil {
		db.Close()
		return nil, err
	}
	if info, statErr := os.Stat(path); statErr == nil && !info.IsDir() {
		// The database and SQLite WAL/SHM sidecars contain session and OAuth
		// token hashes. Keep all of them private when the host's umask is more
		// permissive than expected.
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Chmod(path+suffix, 0o600)
		}
	}
	return s, nil
}

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS schema_migrations (
  version INTEGER PRIMARY KEY,
  applied_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS lunas (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  public_key TEXT NOT NULL DEFAULT '',
  version TEXT NOT NULL DEFAULT '',
  os TEXT NOT NULL DEFAULT '',
  arch TEXT NOT NULL DEFAULT '',
  revoked INTEGER NOT NULL DEFAULT 0,
  last_seen TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS lunas_name_unique ON lunas (lower(name));
CREATE TABLE IF NOT EXISTS luna_enrollment_tokens (
  id TEXT PRIMARY KEY,
  luna_id TEXT NOT NULL REFERENCES lunas(id) ON DELETE CASCADE,
  token_hash TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS enrollment_token_hash_idx ON luna_enrollment_tokens(token_hash);
CREATE TABLE IF NOT EXISTS projects (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS projects_name_unique ON projects (lower(name));
CREATE TABLE IF NOT EXISTS project_mounts (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  luna_id TEXT NOT NULL REFERENCES lunas(id) ON DELETE RESTRICT,
  path TEXT NOT NULL,
  alias TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  can_read INTEGER NOT NULL DEFAULT 1,
  can_write INTEGER NOT NULL DEFAULT 0,
  can_exec INTEGER NOT NULL DEFAULT 0,
  can_http INTEGER NOT NULL DEFAULT 0,
  can_tunnel INTEGER NOT NULL DEFAULT 0,
  UNIQUE(project_id, luna_id, path)
);
CREATE UNIQUE INDEX IF NOT EXISTS project_mounts_canonical_unique ON project_mounts(project_id, luna_id, lower(path));
CREATE TABLE IF NOT EXISTS web_sessions (
  id TEXT PRIMARY KEY,
  token_hash TEXT NOT NULL UNIQUE,
  csrf_token TEXT NOT NULL,
  password_fingerprint TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS web_sessions_expiry_idx ON web_sessions(expires_at);
CREATE TABLE IF NOT EXISTS oauth_clients (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL UNIQUE,
  metadata_json TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_codes (
  code_hash TEXT PRIMARY KEY,
  client_id TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  resource TEXT NOT NULL,
  scope TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS oauth_tokens (
  token_hash TEXT PRIMARY KEY,
  token_type TEXT NOT NULL,
  client_id TEXT NOT NULL,
  resource TEXT NOT NULL,
  scope TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  refresh_hash TEXT NOT NULL DEFAULT '',
  refresh_expires_at TEXT NOT NULL DEFAULT '',
  revoked_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS oauth_refresh_idx ON oauth_tokens(refresh_hash);
CREATE TABLE IF NOT EXISTS audit_events (
  id TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  project_id TEXT NOT NULL DEFAULT '',
  mount_id TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL,
  outcome TEXT NOT NULL,
  code TEXT NOT NULL DEFAULT '',
  duration_ms INTEGER NOT NULL DEFAULT 0,
  bytes INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS audit_events_created_idx ON audit_events(created_at);
CREATE TABLE IF NOT EXISTS tunnels (
  id TEXT PRIMARY KEY,
  secret_hash TEXT NOT NULL UNIQUE,
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  mount_id TEXT NOT NULL REFERENCES project_mounts(id) ON DELETE CASCADE,
  luna_id TEXT NOT NULL REFERENCES lunas(id) ON DELETE CASCADE,
  process_id TEXT NOT NULL,
  target_port INTEGER NOT NULL,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  closed_at TEXT NOT NULL DEFAULT '',
  last_accessed_at TEXT NOT NULL DEFAULT '',
  request_count INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS tunnels_project_idx ON tunnels(project_id, created_at DESC);
CREATE INDEX IF NOT EXISTS tunnels_mount_idx ON tunnels(mount_id, created_at DESC);
`)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(1,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if err := s.migrateMountMetadata(); err != nil {
		return err
	}
	return s.migrateTunnelPermission()
}

func (s *Store) migrateTunnelPermission() error {
	rows, err := s.db.Query(`PRAGMA table_info(project_mounts)`)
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
	if !columns["can_tunnel"] {
		if _, err := s.db.Exec(`ALTER TABLE project_mounts ADD COLUMN can_tunnel INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(3,?)`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) migrateMountMetadata() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	columns := map[string]bool{}
	rows, err := tx.Query(`PRAGMA table_info(project_mounts)`)
	if err != nil {
		return err
	}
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
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !columns["alias"] {
		if _, err := tx.Exec(`ALTER TABLE project_mounts ADD COLUMN alias TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !columns["description"] {
		if _, err := tx.Exec(`ALTER TABLE project_mounts ADD COLUMN description TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}

	legacyRows, err := tx.Query(`SELECT id,path,alias FROM project_mounts`)
	if err != nil {
		return err
	}
	for legacyRows.Next() {
		var id, path, alias string
		if err := legacyRows.Scan(&id, &path, &alias); err != nil {
			legacyRows.Close()
			return err
		}
		if strings.TrimSpace(alias) == "" {
			if _, err := tx.Exec(`UPDATE project_mounts SET alias=? WHERE id=?`, defaultMountAlias(path), id); err != nil {
				legacyRows.Close()
				return err
			}
		}
	}
	if err := legacyRows.Err(); err != nil {
		legacyRows.Close()
		return err
	}
	if err := legacyRows.Close(); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE project_mounts SET description='' WHERE description IS NULL`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(2,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func HashSecret(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (s *Store) CreateLuna(name string) (*Enrollment, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("luna name is required")
	}
	id := uuid.NewString()
	token := uuid.NewString() + uuid.NewString()
	now := time.Now().UTC()
	_, err := s.db.Exec(`INSERT INTO lunas(id,name) VALUES(?,?)`, id, name)
	if err != nil {
		return nil, fmt.Errorf("create luna: %w", err)
	}
	_, err = s.db.Exec(`INSERT INTO luna_enrollment_tokens(id,luna_id,token_hash,expires_at) VALUES(?,?,?,?)`, uuid.NewString(), id, HashSecret(token), now.Add(15*time.Minute).Format(time.RFC3339Nano))
	if err != nil {
		return nil, fmt.Errorf("create enrollment token: %w", err)
	}
	return &Enrollment{Luna: Luna{ID: id, Name: name}, Token: token}, nil
}

// RotateLunaToken creates a fresh one-time enrollment token for an existing
// Luna. Any previously issued, unused tokens are invalidated first.
func (s *Store) RotateLunaToken(lunaID string) (*Enrollment, error) {
	luna, err := s.GetLuna(lunaID)
	if err != nil {
		return nil, err
	}
	if luna.Revoked {
		return nil, errors.New("luna is revoked")
	}
	token := uuid.NewString() + uuid.NewString()
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE luna_enrollment_tokens SET used_at=? WHERE luna_id=? AND used_at=''`, now.Format(time.RFC3339Nano), lunaID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO luna_enrollment_tokens(id,luna_id,token_hash,expires_at) VALUES(?,?,?,?)`, uuid.NewString(), lunaID, HashSecret(token), now.Add(15*time.Minute).Format(time.RFC3339Nano)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Enrollment{Luna: *luna, Token: token}, nil
}

func (s *Store) EnrollLuna(token, publicKey, version, goos, arch string) (*Luna, error) {
	tokenHash := HashSecret(token)
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var tokenID, lunaID, expires, used string
	err = tx.QueryRow(`SELECT id,luna_id,expires_at,used_at FROM luna_enrollment_tokens WHERE token_hash=?`, tokenHash).Scan(&tokenID, &lunaID, &expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("invalid enrollment token")
	}
	if err != nil {
		return nil, err
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || !expiresAt.After(now) || used != "" {
		return nil, errors.New("expired or already used enrollment token")
	}
	if publicKey == "" {
		return nil, errors.New("public key is required")
	}
	decodedKey, keyErr := base64.RawURLEncoding.DecodeString(publicKey)
	if keyErr != nil || len(decodedKey) != ed25519.PublicKeySize {
		return nil, errors.New("public key must be a base64url Ed25519 public key")
	}
	result, err := tx.Exec(`UPDATE luna_enrollment_tokens SET used_at=? WHERE id=? AND used_at=''`, now.Format(time.RFC3339Nano), tokenID)
	if err != nil {
		return nil, err
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		return nil, errors.New("expired or already used enrollment token")
	}
	if _, err := tx.Exec(`UPDATE lunas SET public_key=?,version=?,os=?,arch=?,revoked=0,last_seen=? WHERE id=?`, publicKey, version, goos, arch, now.Format(time.RFC3339Nano), lunaID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetLuna(lunaID)
}

func (s *Store) GetLuna(id string) (*Luna, error) {
	var l Luna
	var revoked int
	var seen string
	err := s.db.QueryRow(`SELECT id,name,public_key,version,os,arch,revoked,last_seen FROM lunas WHERE id=?`, id).Scan(&l.ID, &l.Name, &l.PublicKey, &l.Version, &l.OS, &l.Arch, &revoked, &seen)
	if err != nil {
		return nil, err
	}
	l.Revoked = revoked != 0
	if seen != "" {
		l.LastSeen, _ = time.Parse(time.RFC3339Nano, seen)
	}
	return &l, nil
}

func (s *Store) ListLunas() ([]Luna, error) {
	rows, err := s.db.Query(`SELECT id,name,public_key,version,os,arch,revoked,last_seen FROM lunas ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Luna
	for rows.Next() {
		var l Luna
		var revoked int
		var seen string
		if err := rows.Scan(&l.ID, &l.Name, &l.PublicKey, &l.Version, &l.OS, &l.Arch, &revoked, &seen); err != nil {
			return nil, err
		}
		l.Revoked = revoked != 0
		if seen != "" {
			l.LastSeen, _ = time.Parse(time.RFC3339Nano, seen)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) TouchLuna(id string) error {
	_, err := s.db.Exec(`UPDATE lunas SET last_seen=? WHERE id=? AND revoked=0`, time.Now().UTC().Format(time.RFC3339Nano), id)
	return err
}

func (s *Store) RenameLuna(id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("luna name is required")
	}
	_, err := s.db.Exec(`UPDATE lunas SET name=? WHERE id=?`, name, id)
	return err
}

func (s *Store) DeleteLuna(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var mountCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM project_mounts WHERE luna_id=?`, id).Scan(&mountCount); err != nil {
		return err
	}
	if mountCount > 0 {
		return ErrLunaHasMounts
	}
	if _, err := tx.Exec(`DELETE FROM lunas WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) RevokeLuna(id string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE lunas SET revoked=1 WHERE id=?`, id); err != nil {
		return err
	}
	// A revoked Luna must not be able to re-enroll itself with a token that
	// was issued before revocation. The operator can rotate a token only after
	// explicitly creating a new Luna identity.
	if _, err := tx.Exec(`UPDATE luna_enrollment_tokens SET used_at=? WHERE luna_id=? AND used_at=''`, now, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) CreateProject(name string) (*Project, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("project name is required")
	}
	p := &Project{ID: uuid.NewString(), Name: name, CreatedAt: time.Now().UTC()}
	_, err := s.db.Exec(`INSERT INTO projects(id,name,created_at) VALUES(?,?,?)`, p.ID, p.Name, p.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		return nil, fmt.Errorf("create project: %w", err)
	}
	return p, nil
}

func (s *Store) GetProject(id string) (*Project, error) {
	var p Project
	var created string
	err := s.db.QueryRow(`SELECT id,name,created_at FROM projects WHERE id=?`, id).Scan(&p.ID, &p.Name, &created)
	if err != nil {
		return nil, err
	}
	p.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	return &p, nil
}

func (s *Store) ListProjects() ([]Project, error) {
	rows, err := s.db.Query(`SELECT id,name,created_at FROM projects ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		var created string
		if err := rows.Scan(&p.ID, &p.Name, &created); err != nil {
			return nil, err
		}
		p.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) DeleteProject(id string) error {
	_, err := s.db.Exec(`DELETE FROM projects WHERE id=?`, id)
	return err
}

func (s *Store) RenameProject(id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("project name is required")
	}
	_, err := s.db.Exec(`UPDATE projects SET name=? WHERE id=?`, name, id)
	return err
}

const (
	maxMountAliasRunes       = 80
	maxMountDescriptionRunes = 500
)

func defaultMountAlias(value string) string {
	cleaned := filepath.Clean(strings.TrimSpace(value))
	base := filepath.Base(cleaned)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "root"
	}
	return base
}

func normalizeMountMetadata(path, alias, description string) (string, string, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		alias = defaultMountAlias(path)
	}
	if !utf8.ValidString(alias) {
		return "", "", errors.New("mount alias must be valid UTF-8")
	}
	if strings.ContainsAny(alias, "\x00\r\n") {
		return "", "", errors.New("mount alias must be a single line")
	}
	if utf8.RuneCountInString(alias) > maxMountAliasRunes {
		return "", "", fmt.Errorf("mount alias must be at most %d characters", maxMountAliasRunes)
	}

	description = strings.TrimSpace(description)
	if !utf8.ValidString(description) {
		return "", "", errors.New("mount description must be valid UTF-8")
	}
	if strings.ContainsRune(description, '\x00') {
		return "", "", errors.New("mount description contains an invalid character")
	}
	if utf8.RuneCountInString(description) > maxMountDescriptionRunes {
		return "", "", fmt.Errorf("mount description must be at most %d characters", maxMountDescriptionRunes)
	}
	return alias, description, nil
}

func (s *Store) AddMount(projectID, lunaID, path string, canRead, canWrite, canExec, canHTTP bool) (*Mount, error) {
	return s.AddMountWithMetadata(projectID, lunaID, path, "", "", canRead, canWrite, canExec, canHTTP, false)
}

func (s *Store) AddMountWithMetadata(projectID, lunaID, path, alias, description string, canRead, canWrite, canExec, canHTTP bool, tunnel ...bool) (*Mount, error) {
	canTunnel := len(tunnel) > 0 && tunnel[0]
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return nil, errors.New("mount path must be absolute")
	}
	path = filepath.Clean(path)
	alias, description, err := normalizeMountMetadata(path, alias, description)
	if err != nil {
		return nil, err
	}
	m := &Mount{ID: uuid.NewString(), ProjectID: projectID, LunaID: lunaID, Path: path, Alias: alias, Description: description, CanRead: canRead, CanWrite: canWrite, CanExec: canExec, CanHTTP: canHTTP, CanTunnel: canTunnel}
	_, err = s.db.Exec(`INSERT INTO project_mounts(id,project_id,luna_id,path,alias,description,can_read,can_write,can_exec,can_http,can_tunnel) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, m.ID, m.ProjectID, m.LunaID, m.Path, m.Alias, m.Description, boolInt(canRead), boolInt(canWrite), boolInt(canExec), boolInt(canHTTP), boolInt(canTunnel))
	if err != nil {
		return nil, fmt.Errorf("add mount: %w", err)
	}
	return s.GetMount(m.ID)
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *Store) GetMount(id string) (*Mount, error) {
	var m Mount
	var r, w, x, h, t int
	err := s.db.QueryRow(`SELECT m.id,m.project_id,m.luna_id,l.name,m.alias,m.description,m.path,m.can_read,m.can_write,m.can_exec,m.can_http,m.can_tunnel FROM project_mounts m JOIN lunas l ON l.id=m.luna_id WHERE m.id=?`, id).Scan(&m.ID, &m.ProjectID, &m.LunaID, &m.LunaName, &m.Alias, &m.Description, &m.Path, &r, &w, &x, &h, &t)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.Alias) == "" {
		m.Alias = defaultMountAlias(m.Path)
	}
	m.CanRead, m.CanWrite, m.CanExec, m.CanHTTP, m.CanTunnel = r != 0, w != 0, x != 0, h != 0, t != 0
	return &m, nil
}

func (s *Store) ListMounts(projectID string) ([]Mount, error) {
	rows, err := s.db.Query(`SELECT m.id,m.project_id,m.luna_id,l.name,m.alias,m.description,m.path,m.can_read,m.can_write,m.can_exec,m.can_http,m.can_tunnel FROM project_mounts m JOIN lunas l ON l.id=m.luna_id WHERE m.project_id=? ORDER BY lower(l.name),m.path`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Mount, 0)
	for rows.Next() {
		var m Mount
		var r, w, x, h, t int
		if err := rows.Scan(&m.ID, &m.ProjectID, &m.LunaID, &m.LunaName, &m.Alias, &m.Description, &m.Path, &r, &w, &x, &h, &t); err != nil {
			return nil, err
		}
		if strings.TrimSpace(m.Alias) == "" {
			m.Alias = defaultMountAlias(m.Path)
		}
		m.CanRead, m.CanWrite, m.CanExec, m.CanHTTP, m.CanTunnel = r != 0, w != 0, x != 0, h != 0, t != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) UpdateMountPermissions(id string, canRead, canWrite, canExec, canHTTP bool) error {
	_, err := s.db.Exec(`UPDATE project_mounts SET can_read=?,can_write=?,can_exec=?,can_http=? WHERE id=?`, boolInt(canRead), boolInt(canWrite), boolInt(canExec), boolInt(canHTTP), id)
	return err
}

func (s *Store) UpdateMount(id, alias, description string, canRead, canWrite, canExec, canHTTP bool, tunnel ...bool) error {
	canTunnel := len(tunnel) > 0 && tunnel[0]
	mount, err := s.GetMount(id)
	if err != nil {
		return err
	}
	alias, description, err = normalizeMountMetadata(mount.Path, alias, description)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE project_mounts SET alias=?,description=?,can_read=?,can_write=?,can_exec=?,can_http=?,can_tunnel=? WHERE id=?`, alias, description, boolInt(canRead), boolInt(canWrite), boolInt(canExec), boolInt(canHTTP), boolInt(canTunnel), id)
	return err
}

func (s *Store) DeleteMount(id string) error {
	_, err := s.db.Exec(`DELETE FROM project_mounts WHERE id=?`, id)
	return err
}

func (s *Store) RecordAudit(projectID, mountID, tool, outcome, code string, duration time.Duration, bytes int64) error {
	_, err := s.db.Exec(`INSERT INTO audit_events(id,created_at,project_id,mount_id,tool,outcome,code,duration_ms,bytes) VALUES(?,?,?,?,?,?,?,?,?)`, uuid.NewString(), time.Now().UTC().Format(time.RFC3339Nano), projectID, mountID, tool, outcome, code, duration.Milliseconds(), bytes)
	return err
}

func (s *Store) Backup(output string) error {
	if output == "" || filepath.Clean(output) == "." {
		return errors.New("backup output is required")
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o700); err != nil {
		return err
	}
	_, err := s.db.Exec(`VACUUM INTO ?`, output)
	if err == nil {
		_ = os.Chmod(output, 0o600)
	}
	return err
}
