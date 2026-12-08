package store

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

var ErrLunaHasMounts = errors.New("luna has project mounts")

const (
	AuditRetention     = 30 * 24 * time.Hour
	AuditPruneInterval = time.Minute
)

type Luna struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	PublicKey         string    `json:"public_key,omitempty"`
	Version           string    `json:"version,omitempty"`
	OS                string    `json:"os,omitempty"`
	Arch              string    `json:"arch,omitempty"`
	Revoked           bool      `json:"revoked"`
	LastSeen          time.Time `json:"last_seen,omitempty"`
	KeepAwakeMode     string    `json:"keep_awake_mode"`
	KeepAwakeRevision int64     `json:"keep_awake_revision"`
}

type Project struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// MCPTokenRecord contains only the persisted metadata needed to authenticate
// a project bearer token. The raw token is intentionally never represented in
// the store package.
type MCPTokenRecord struct {
	ProjectID string
	Scope     string
	CreatedAt time.Time
}

type Mount struct {
	LunaOS      string `json:"-"`
	LunaRevoked bool   `json:"-"`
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
	CanComputer bool   `json:"computer_use"`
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
	dsn, filePath, err := sqliteDSN(path)
	if err != nil {
		return nil, err
	}
	if filePath != "" {
		if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateTunnelSecret(); err != nil {
		db.Close()
		return nil, err
	}
	if info, statErr := os.Stat(filePath); statErr == nil && !info.IsDir() {
		// The database and SQLite WAL/SHM sidecars contain session and OAuth
		// token hashes. Keep all of them private when the host's umask is more
		// permissive than expected.
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Chmod(filePath+suffix, 0o600)
		}
	}
	return s, nil
}

func sqliteDSN(path string) (dsn, filePath string, err error) {
	var uri *url.URL
	if strings.HasPrefix(path, "file:") {
		uri, err = url.Parse(path)
		if err != nil {
			return "", "", fmt.Errorf("parse sqlite URI: %w", err)
		}
		filePath = uri.Path
		if uri.Opaque != "" {
			filePath, err = url.PathUnescape(uri.Opaque)
			if err != nil {
				return "", "", fmt.Errorf("parse sqlite URI path: %w", err)
			}
		}
		if len(filePath) > 1 && filePath[0] == '/' && filepath.VolumeName(filepath.FromSlash(filePath[1:])) != "" {
			filePath = filePath[1:]
		}
	} else if path == ":memory:" || strings.HasPrefix(path, ":memory:?") {
		uri, err = url.Parse("file:" + path)
		if err != nil {
			return "", "", fmt.Errorf("parse sqlite memory URI: %w", err)
		}
	} else {
		filePath, err = filepath.Abs(path)
		if err != nil {
			return "", "", fmt.Errorf("resolve database path: %w", err)
		}
		// Escape filesystem names before adding query parameters so characters
		// such as '?' and '#' remain part of the filename.
		uriPath := filepath.ToSlash(filePath)
		if !strings.HasPrefix(uriPath, "/") {
			uriPath = "/" + uriPath // Windows drive letters belong in the path, not the URI host.
		}
		uri = &url.URL{Scheme: "file", Path: uriPath}
	}
	query, err := url.ParseQuery(uri.RawQuery)
	if err != nil {
		return "", "", fmt.Errorf("parse sqlite URI query: %w", err)
	}
	if filePath == ":memory:" || query.Get("mode") == "memory" {
		filePath = ""
	}
	// database/sql may discard a connection when a transaction's context is
	// canceled. The driver must configure replacements as well as the first
	// connection; executing these PRAGMAs only at startup loses this state.
	for _, pragma := range []string{"busy_timeout=2000", "journal_mode=WAL", "foreign_keys=ON", "synchronous=NORMAL"} {
		query.Add("_pragma", pragma)
	}
	uri.RawQuery = query.Encode()
	return uri.String(), filepath.FromSlash(filePath), nil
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
  last_seen TEXT NOT NULL DEFAULT '',
  keep_awake_mode TEXT NOT NULL DEFAULT 'display',
  keep_awake_revision INTEGER NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX IF NOT EXISTS lunas_name_unique ON lunas (lower(name));
CREATE TABLE IF NOT EXISTS luna_updates (
  luna_id TEXT PRIMARY KEY REFERENCES lunas(id) ON DELETE CASCADE,
  request_id TEXT NOT NULL,
  target_version TEXT NOT NULL,
  state TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  message TEXT NOT NULL DEFAULT ''
);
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
  can_computer INTEGER NOT NULL DEFAULT 0,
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
	refresh_grace_until TEXT NOT NULL DEFAULT '',
	refresh_replay_count INTEGER NOT NULL DEFAULT 0,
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
  bytes INTEGER NOT NULL DEFAULT 0,
  request_id TEXT NOT NULL DEFAULT '',
  endpoint TEXT NOT NULL DEFAULT '',
	grant_type TEXT NOT NULL DEFAULT '',
	client_id_hash TEXT NOT NULL DEFAULT '',
	http_status INTEGER NOT NULL DEFAULT 0,
	diagnostic_code TEXT NOT NULL DEFAULT '',
	audit_queue_delay_ms INTEGER NOT NULL DEFAULT 0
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
CREATE INDEX IF NOT EXISTS tunnels_open_luna_idx ON tunnels(luna_id) WHERE closed_at='';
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
	if err := s.migrateTunnelPermission(); err != nil {
		return err
	}
	if err := s.migrateAuditEvents(); err != nil {
		return err
	}
	if err := s.migrateOAuthTokens(); err != nil {
		return err
	}
	if err := s.migrateMCPTokens(); err != nil {
		return err
	}
	if err := s.migrateComputerPermission(); err != nil {
		return err
	}
	if err := s.migrateLunaKeepAwake(); err != nil {
		return err
	}
	if err := s.migrateOAuthSettings(); err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(13,?)`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) migrateAuditEvents() error {
	rows, err := s.db.Query(`PRAGMA table_info(audit_events)`)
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
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for name, definition := range map[string]string{
		"method":               `TEXT NOT NULL DEFAULT 'tools/call'`,
		"category":             `TEXT NOT NULL DEFAULT 'business'`,
		"input_bytes":          `INTEGER NOT NULL DEFAULT 0`,
		"input_sha256":         `TEXT NOT NULL DEFAULT ''`,
		"output_sha256":        `TEXT NOT NULL DEFAULT ''`,
		"request_id":           `TEXT NOT NULL DEFAULT ''`,
		"endpoint":             `TEXT NOT NULL DEFAULT ''`,
		"grant_type":           `TEXT NOT NULL DEFAULT ''`,
		"client_id_hash":       `TEXT NOT NULL DEFAULT ''`,
		"http_status":          `INTEGER NOT NULL DEFAULT 0`,
		"diagnostic_code":      `TEXT NOT NULL DEFAULT ''`,
		"audit_queue_delay_ms": `INTEGER NOT NULL DEFAULT 0`,
	} {
		if columns[name] {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE audit_events ADD COLUMN ` + name + ` ` + definition); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(`UPDATE audit_events SET method='tools/call' WHERE method='' OR method IS NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`UPDATE audit_events SET category='business' WHERE category='' OR category IS NULL`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS audit_events_project_created_idx ON audit_events(project_id, created_at DESC)`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS audit_events_category_created_idx ON audit_events(category, created_at DESC)`); err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(5,?)`, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(7,?)`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) migrateOAuthTokens() error {
	rows, err := s.db.Query(`PRAGMA table_info(oauth_tokens)`)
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
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !columns["refresh_grace_until"] {
		if _, err := s.db.Exec(`ALTER TABLE oauth_tokens ADD COLUMN refresh_grace_until TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !columns["refresh_replay_count"] {
		if _, err := s.db.Exec(`ALTER TABLE oauth_tokens ADD COLUMN refresh_replay_count INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err = s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(6,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(8,?)`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) migrateMCPTokens() error {
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS mcp_tokens (
  project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  token_hash TEXT NOT NULL UNIQUE,
  scope TEXT NOT NULL,
  created_at TEXT NOT NULL
);`); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(9,?)`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// migrateComputerPermission intentionally leaves all existing mounts disabled.
// Adding a desktop permission never expands previously issued token scopes.
func (s *Store) migrateComputerPermission() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`PRAGMA table_info(project_mounts)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		if name == "can_computer" {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !found {
		if _, err := tx.Exec(`ALTER TABLE project_mounts ADD COLUMN can_computer INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(version,applied_at) VALUES(10,?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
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
	return &Enrollment{Luna: Luna{ID: id, Name: name, KeepAwakeMode: "display", KeepAwakeRevision: 1}, Token: token}, nil
}

// RotateLunaToken invalidates the Luna's current device credential and creates
// a fresh one-time enrollment token. The Luna keeps its identity and mounts,
// but must enroll again before it can authenticate a new agent connection.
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
	if _, err := tx.Exec(`UPDATE lunas SET public_key='' WHERE id=? AND revoked=0`, lunaID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE luna_enrollment_tokens SET used_at=? WHERE luna_id=? AND used_at=''`, now.Format(time.RFC3339Nano), lunaID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO luna_enrollment_tokens(id,luna_id,token_hash,expires_at) VALUES(?,?,?,?)`, uuid.NewString(), lunaID, HashSecret(token), now.Add(15*time.Minute).Format(time.RFC3339Nano)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	luna.PublicKey = ""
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
	return s.GetLunaContext(context.Background(), id)
}

func (s *Store) GetLunaContext(ctx context.Context, id string) (*Luna, error) {
	var l Luna
	var revoked int
	var seen string
	err := s.db.QueryRowContext(ctx, `SELECT id,name,public_key,version,os,arch,revoked,last_seen,keep_awake_mode,keep_awake_revision FROM lunas WHERE id=?`, id).Scan(&l.ID, &l.Name, &l.PublicKey, &l.Version, &l.OS, &l.Arch, &revoked, &seen, &l.KeepAwakeMode, &l.KeepAwakeRevision)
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
	rows, err := s.db.Query(`SELECT id,name,public_key,version,os,arch,revoked,last_seen,keep_awake_mode,keep_awake_revision FROM lunas ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Luna
	for rows.Next() {
		var l Luna
		var revoked int
		var seen string
		if err := rows.Scan(&l.ID, &l.Name, &l.PublicKey, &l.Version, &l.OS, &l.Arch, &revoked, &seen, &l.KeepAwakeMode, &l.KeepAwakeRevision); err != nil {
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

func (s *Store) UpdateLunaRuntime(id, version, goos, arch string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`UPDATE lunas SET
		version=CASE WHEN ?='' THEN version ELSE ? END,
		os=CASE WHEN ?='' THEN os ELSE ? END,
		arch=CASE WHEN ?='' THEN arch ELSE ? END,
		last_seen=?
		WHERE id=? AND revoked=0`, version, version, goos, goos, arch, arch, now, id)
	if err != nil {
		return err
	}
	// This method is invoked only by an authenticated Hello, including when
	// the administrator has closed the panel or Terra has restarted.
	if _, err := tx.Exec(`UPDATE luna_updates SET state='succeeded',message=''
		WHERE luna_id=? AND target_version=? AND state IN ('updating','unconfirmed')
		AND EXISTS (SELECT 1 FROM lunas WHERE id=? AND revoked=0)`, id, version, id); err != nil {
		return err
	}
	return tx.Commit()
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
	return s.GetProjectContext(context.Background(), id)
}

func (s *Store) GetProjectContext(ctx context.Context, id string) (*Project, error) {
	var p Project
	var created string
	err := s.db.QueryRowContext(ctx, `SELECT id,name,created_at FROM projects WHERE id=?`, id).Scan(&p.ID, &p.Name, &created)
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

// ReplaceMCPToken stores the single active bearer token for a project. The
// caller supplies only the hash; replacing the row invalidates the previous
// token atomically when the statement commits.
func (s *Store) ReplaceMCPToken(ctx context.Context, projectID, tokenHash, scope string, createdAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO mcp_tokens(project_id,token_hash,scope,created_at)
VALUES(?,?,?,?)
ON CONFLICT(project_id) DO UPDATE SET token_hash=excluded.token_hash,scope=excluded.scope,created_at=excluded.created_at`,
		projectID, tokenHash, scope, createdAt.UTC().Format(time.RFC3339Nano))
	return err
}

// FindMCPTokenByHash returns token metadata without ever returning the raw
// bearer credential.
func (s *Store) FindMCPTokenByHash(ctx context.Context, tokenHash string) (*MCPTokenRecord, error) {
	var record MCPTokenRecord
	var created string
	if err := s.db.QueryRowContext(ctx, `SELECT project_id,scope,created_at FROM mcp_tokens WHERE token_hash=?`, tokenHash).Scan(&record.ProjectID, &record.Scope, &created); err != nil {
		return nil, err
	}
	var err error
	record.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// MCPTokenCreatedAt returns the active token's creation time. sql.ErrNoRows
// means the project has not generated a token or its token was revoked.
func (s *Store) MCPTokenCreatedAt(ctx context.Context, projectID string) (time.Time, error) {
	var created string
	if err := s.db.QueryRowContext(ctx, `SELECT created_at FROM mcp_tokens WHERE project_id=?`, projectID).Scan(&created); err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, created)
}

// RevokeMCPToken removes the active bearer token. It is intentionally
// idempotent so a repeated admin action cannot restore access.
func (s *Store) RevokeMCPToken(ctx context.Context, projectID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM mcp_tokens WHERE project_id=?`, projectID)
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
	cleaned := protocol.CleanMountPath(strings.TrimSpace(value))
	base := protocol.MountBaseName(cleaned)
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

// AddMountWithMetadata accepts optional tunnel and computer-use permissions, in that order.
func (s *Store) AddMountWithMetadata(projectID, lunaID, path, alias, description string, canRead, canWrite, canExec, canHTTP bool, permissions ...bool) (*Mount, error) {
	canTunnel := len(permissions) > 0 && permissions[0]
	path = strings.TrimSpace(path)
	if path == "" || !protocol.IsAbsoluteMountPath(path) {
		return nil, errors.New("mount path must be absolute")
	}
	path = protocol.CleanMountPath(path)
	alias, description, err := normalizeMountMetadata(path, alias, description)
	if err != nil {
		return nil, err
	}
	m := &Mount{ID: uuid.NewString(), ProjectID: projectID, LunaID: lunaID, Path: path, Alias: alias, Description: description, CanRead: canRead, CanWrite: canWrite, CanExec: canExec, CanHTTP: canHTTP, CanTunnel: canTunnel, CanComputer: len(permissions) > 1 && permissions[1]}
	_, err = s.db.Exec(`INSERT INTO project_mounts(id,project_id,luna_id,path,alias,description,can_read,can_write,can_exec,can_http,can_tunnel,can_computer) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, m.ID, m.ProjectID, m.LunaID, m.Path, m.Alias, m.Description, boolInt(canRead), boolInt(canWrite), boolInt(canExec), boolInt(canHTTP), boolInt(canTunnel), boolInt(m.CanComputer))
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
	return s.GetMountContext(context.Background(), id)
}

func (s *Store) GetMountContext(ctx context.Context, id string) (*Mount, error) {
	var m Mount
	var r, w, x, h, t, c int
	err := s.db.QueryRowContext(ctx, `SELECT m.id,m.project_id,m.luna_id,l.name,l.os,l.revoked,m.alias,m.description,m.path,m.can_read,m.can_write,m.can_exec,m.can_http,m.can_tunnel,m.can_computer FROM project_mounts m JOIN lunas l ON l.id=m.luna_id WHERE m.id=?`, id).Scan(&m.ID, &m.ProjectID, &m.LunaID, &m.LunaName, &m.LunaOS, &m.LunaRevoked, &m.Alias, &m.Description, &m.Path, &r, &w, &x, &h, &t, &c)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.Alias) == "" {
		m.Alias = defaultMountAlias(m.Path)
	}
	m.CanRead, m.CanWrite, m.CanExec, m.CanHTTP, m.CanTunnel, m.CanComputer = r != 0, w != 0, x != 0, h != 0, t != 0, c != 0
	return &m, nil
}

func (s *Store) ListMounts(projectID string) ([]Mount, error) {
	return s.ListMountsContext(context.Background(), projectID)
}

func (s *Store) ListMountsContext(ctx context.Context, projectID string) ([]Mount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.id,m.project_id,m.luna_id,l.name,l.os,l.revoked,m.alias,m.description,m.path,m.can_read,m.can_write,m.can_exec,m.can_http,m.can_tunnel,m.can_computer FROM project_mounts m JOIN lunas l ON l.id=m.luna_id WHERE m.project_id=? ORDER BY lower(l.name),m.path`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Mount, 0)
	for rows.Next() {
		var m Mount
		var r, w, x, h, t, c int
		if err := rows.Scan(&m.ID, &m.ProjectID, &m.LunaID, &m.LunaName, &m.LunaOS, &m.LunaRevoked, &m.Alias, &m.Description, &m.Path, &r, &w, &x, &h, &t, &c); err != nil {
			return nil, err
		}
		if strings.TrimSpace(m.Alias) == "" {
			m.Alias = defaultMountAlias(m.Path)
		}
		m.CanRead, m.CanWrite, m.CanExec, m.CanHTTP, m.CanTunnel, m.CanComputer = r != 0, w != 0, x != 0, h != 0, t != 0, c != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) UpdateMountPermissions(id string, canRead, canWrite, canExec, canHTTP bool) error {
	_, err := s.db.Exec(`UPDATE project_mounts SET can_read=?,can_write=?,can_exec=?,can_http=? WHERE id=?`, boolInt(canRead), boolInt(canWrite), boolInt(canExec), boolInt(canHTTP), id)
	return err
}

// UpdateMount accepts optional tunnel and computer-use permissions, in that order.
// Omitting computer-use preserves its current value for older API clients.
func (s *Store) UpdateMount(id, alias, description string, canRead, canWrite, canExec, canHTTP bool, permissions ...bool) error {
	canTunnel := len(permissions) > 0 && permissions[0]
	mount, err := s.GetMount(id)
	if err != nil {
		return err
	}
	alias, description, err = normalizeMountMetadata(mount.Path, alias, description)
	if err != nil {
		return err
	}
	query := `UPDATE project_mounts SET alias=?,description=?,can_read=?,can_write=?,can_exec=?,can_http=?,can_tunnel=?`
	args := []any{alias, description, boolInt(canRead), boolInt(canWrite), boolInt(canExec), boolInt(canHTTP), boolInt(canTunnel)}
	// Older callers only supply tunnel. Preserve the desktop permission unless
	// the caller explicitly supplies the second optional permission.
	if len(permissions) > 1 {
		query += `,can_computer=?`
		args = append(args, boolInt(permissions[1]))
	}
	args = append(args, id)
	_, err = s.db.Exec(query+` WHERE id=?`, args...)
	return err
}

func (s *Store) DeleteMount(id string) error {
	_, err := s.db.Exec(`DELETE FROM project_mounts WHERE id=?`, id)
	return err
}

type AuditEvent struct {
	ID                string    `json:"id"`
	CreatedAt         time.Time `json:"created_at"`
	ProjectID         string    `json:"project_id"`
	ProjectName       string    `json:"project_name"`
	MountID           string    `json:"mount_id,omitempty"`
	Tool              string    `json:"tool,omitempty"`
	Method            string    `json:"method"`
	Category          string    `json:"category"`
	Outcome           string    `json:"outcome"`
	Code              string    `json:"code,omitempty"`
	DurationMS        int64     `json:"duration_ms"`
	InputBytes        int64     `json:"input_bytes"`
	OutputBytes       int64     `json:"output_bytes"`
	InputSHA256       string    `json:"input_sha256,omitempty"`
	OutputSHA256      string    `json:"output_sha256,omitempty"`
	RequestID         string    `json:"request_id,omitempty"`
	Endpoint          string    `json:"endpoint,omitempty"`
	GrantType         string    `json:"grant_type,omitempty"`
	ClientIDHash      string    `json:"client_id_hash,omitempty"`
	HTTPStatus        int       `json:"http_status,omitempty"`
	DiagnosticCode    string    `json:"diagnostic_code,omitempty"`
	AuditQueueDelayMS int64     `json:"audit_queue_delay_ms"`
}

type AuditRecord struct {
	ProjectID         string
	MountID           string
	Tool              string
	Method            string
	Category          string
	Outcome           string
	Code              string
	Duration          time.Duration
	InputBytes        int64
	OutputBytes       int64
	InputSHA256       string
	OutputSHA256      string
	RequestID         string
	Endpoint          string
	GrantType         string
	ClientIDHash      string
	HTTPStatus        int
	DiagnosticCode    string
	AuditQueueDelayMS int64
}

type AuditQuery struct {
	ProjectID string
	Category  string
	Page      int
	PageSize  int
}

type AuditPage struct {
	Items    []AuditEvent `json:"items"`
	Page     int          `json:"page"`
	PageSize int          `json:"page_size"`
	Total    int          `json:"total"`
	HasNext  bool         `json:"has_next"`
}

func (s *Store) RecordMCPEvent(record AuditRecord) error {
	return s.RecordMCPEventContext(context.Background(), record)
}

func (s *Store) RecordOAuthEvent(record AuditRecord) error {
	return s.RecordOAuthEventContext(context.Background(), record)
}

func (s *Store) RecordMCPEventContext(ctx context.Context, record AuditRecord) error {
	return s.recordAuditEventContext(ctx, record)
}

func (s *Store) RecordOAuthEventContext(ctx context.Context, record AuditRecord) error {
	return s.recordAuditEventContext(ctx, record)
}

const insertAuditEventSQL = `
INSERT INTO audit_events(
  id,created_at,project_id,mount_id,tool,method,category,outcome,code,
  duration_ms,bytes,input_bytes,input_sha256,output_sha256,
  request_id,endpoint,grant_type,client_id_hash,http_status,
  diagnostic_code,audit_queue_delay_ms
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

func auditEventArgs(record AuditRecord) []any {
	return []any{
		uuid.NewString(), time.Now().UTC().Format(time.RFC3339Nano), record.ProjectID, record.MountID,
		record.Tool, record.Method, record.Category, record.Outcome, record.Code,
		record.Duration.Milliseconds(), record.OutputBytes, record.InputBytes,
		record.InputSHA256, record.OutputSHA256, record.RequestID, record.Endpoint,
		record.GrantType, record.ClientIDHash, record.HTTPStatus, record.DiagnosticCode,
		record.AuditQueueDelayMS,
	}
}

func (s *Store) recordAuditEventContext(ctx context.Context, record AuditRecord) error {
	_, err := s.db.ExecContext(ctx, insertAuditEventSQL, auditEventArgs(record)...)
	return err
}

// RecordAuditEventsContext writes a batch atomically, acquiring the database
// connection once. Callers should keep batches small to bound connection use.
func (s *Store) RecordAuditEventsContext(ctx context.Context, records []AuditRecord) error {
	if len(records) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, insertAuditEventSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, record := range records {
		if _, err := stmt.ExecContext(ctx, auditEventArgs(record)...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) PruneAuditEvents(before time.Time) error {
	return s.PruneAuditEventsContext(context.Background(), before)
}

func (s *Store) PruneAuditEventsContext(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM audit_events WHERE created_at < ?`, before.UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) ListAuditEvents(query AuditQuery) (AuditPage, error) {
	if query.Page < 1 {
		query.Page = 1
	}
	if query.PageSize < 1 {
		query.PageSize = 50
	}
	if query.PageSize > 100 {
		query.PageSize = 100
	}

	where := []string{"1=1"}
	args := make([]any, 0, 2)
	if query.ProjectID != "" {
		where = append(where, "e.project_id=?")
		args = append(args, query.ProjectID)
	}
	if query.Category != "" {
		where = append(where, "e.category=?")
		args = append(args, query.Category)
	}
	whereSQL := strings.Join(where, " AND ")

	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_events e WHERE `+whereSQL, args...).Scan(&total); err != nil {
		return AuditPage{}, err
	}

	offset := (query.Page - 1) * query.PageSize
	rows, err := s.db.Query(`
SELECT e.id,e.created_at,e.project_id,
       CASE WHEN e.project_id='' THEN '' WHEN p.id IS NULL THEN '已删除项目' ELSE p.name END,
	       e.mount_id,e.tool,e.method,e.category,e.outcome,e.code,e.duration_ms,
	       e.input_bytes,e.bytes,e.input_sha256,e.output_sha256,
	       e.request_id,e.endpoint,e.grant_type,e.client_id_hash,e.http_status,
       e.diagnostic_code,e.audit_queue_delay_ms
FROM audit_events e
LEFT JOIN projects p ON p.id=e.project_id
WHERE `+whereSQL+`
ORDER BY e.created_at DESC,e.id DESC
LIMIT ? OFFSET ?`, append(args, query.PageSize, offset)...)
	if err != nil {
		return AuditPage{}, err
	}
	defer rows.Close()

	items := make([]AuditEvent, 0)
	for rows.Next() {
		var event AuditEvent
		var created string
		if err := rows.Scan(
			&event.ID, &created, &event.ProjectID, &event.ProjectName,
			&event.MountID, &event.Tool, &event.Method, &event.Category,
			&event.Outcome, &event.Code, &event.DurationMS, &event.InputBytes,
			&event.OutputBytes, &event.InputSHA256, &event.OutputSHA256,
			&event.RequestID, &event.Endpoint, &event.GrantType,
			&event.ClientIDHash, &event.HTTPStatus, &event.DiagnosticCode,
			&event.AuditQueueDelayMS,
		); err != nil {
			return AuditPage{}, err
		}
		event.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		items = append(items, event)
	}
	if err := rows.Err(); err != nil {
		return AuditPage{}, err
	}
	return AuditPage{
		Items:    items,
		Page:     query.Page,
		PageSize: query.PageSize,
		Total:    total,
		HasNext:  offset+len(items) < total,
	}, nil
}

func (s *Store) RecordAudit(projectID, mountID, tool, outcome, code string, duration time.Duration, bytes int64) error {
	return s.RecordMCPEvent(AuditRecord{
		ProjectID:   projectID,
		MountID:     mountID,
		Tool:        tool,
		Method:      "tools/call",
		Category:    "business",
		Outcome:     outcome,
		Code:        code,
		Duration:    duration,
		OutputBytes: bytes,
	})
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
