package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnrollmentMountAndBackup(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	enrollment, err := s.CreateLuna("Desk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLuna("desk"); err == nil {
		t.Fatal("expected case-insensitive Luna uniqueness")
	}
	key := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	luna, err := s.EnrollLuna(enrollment.Token, key, "1", "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if luna.ID != enrollment.Luna.ID {
		t.Fatalf("enrolled wrong Luna: %s", luna.ID)
	}
	if _, err := s.EnrollLuna(enrollment.Token, key, "1", "linux", "amd64"); err == nil {
		t.Fatal("expected one-time token rejection")
	}
	project, err := s.CreateProject("Work")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := s.AddMount(project.ID, luna.ID, "/tmp/work", true, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if mount.Alias != "work" || mount.Description != "" || mount.LunaName != "Desk" {
		t.Fatalf("unexpected default mount metadata: %#v", mount)
	}
	if _, err := s.AddMount(project.ID, luna.ID, "/tmp/WORK", true, false, false, false); err == nil {
		t.Fatal("expected case-insensitive canonical mount uniqueness")
	}
	backup := filepath.Join(dir, "backup.db")
	if err := s.Backup(backup); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(backup); err != nil || info.Size() == 0 {
		t.Fatalf("backup missing or empty: %v", err)
	}
}

func TestMountMetadataAndDuplicateAliases(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	enrollment, err := s.CreateLuna("Metadata Desk")
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProject("Metadata Project")
	if err != nil {
		t.Fatal(err)
	}

	first, err := s.AddMountWithMetadata(project.ID, enrollment.Luna.ID, "/data/runtime", "runtime", "运行时构建和测试目录", true, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AddMountWithMetadata(project.ID, enrollment.Luna.ID, "/data/other", "runtime", "另一个运行时目录", true, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if first.Alias != second.Alias {
		t.Fatalf("same-project duplicate aliases should be allowed: %#v %#v", first, second)
	}

	if err := s.UpdateMount(first.ID, "source", "源代码目录", true, true, false, false); err != nil {
		t.Fatal(err)
	}
	updated, err := s.GetMount(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Alias != "source" || updated.Description != "源代码目录" || updated.LunaID != enrollment.Luna.ID || updated.Path != "/data/runtime" {
		t.Fatalf("metadata update lost mount identity: %#v", updated)
	}

	if _, err := s.AddMountWithMetadata(project.ID, enrollment.Luna.ID, "/data/invalid", strings.Repeat("x", maxMountAliasRunes+1), "", true, false, false, false); err == nil {
		t.Fatal("expected overlong alias rejection")
	}
}

func TestLegacyMountMetadataMigration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
INSERT INTO schema_migrations(version, applied_at) VALUES(1, '2026-01-01T00:00:00Z');
CREATE TABLE lunas (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  public_key TEXT NOT NULL DEFAULT '',
  version TEXT NOT NULL DEFAULT '',
  os TEXT NOT NULL DEFAULT '',
  arch TEXT NOT NULL DEFAULT '',
  revoked INTEGER NOT NULL DEFAULT 0,
  last_seen TEXT NOT NULL DEFAULT ''
);
INSERT INTO lunas(id, name) VALUES('legacy-luna', 'Legacy Desk');
CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at TEXT NOT NULL);
INSERT INTO projects(id, name, created_at) VALUES('legacy-project', 'Legacy Project', '2026-01-01T00:00:00Z');
CREATE TABLE project_mounts (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  luna_id TEXT NOT NULL,
  path TEXT NOT NULL,
  can_read INTEGER NOT NULL DEFAULT 1,
  can_write INTEGER NOT NULL DEFAULT 0,
  can_exec INTEGER NOT NULL DEFAULT 0,
  can_http INTEGER NOT NULL DEFAULT 0,
  UNIQUE(project_id, luna_id, path)
);
INSERT INTO project_mounts(id, project_id, luna_id, path) VALUES
  ('legacy-runtime', 'legacy-project', 'legacy-luna', '/data/runtime'),
  ('legacy-root', 'legacy-project', 'legacy-luna', '/');
`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	runtimeMount, err := s.GetMount("legacy-runtime")
	if err != nil {
		t.Fatal(err)
	}
	rootMount, err := s.GetMount("legacy-root")
	if err != nil {
		t.Fatal(err)
	}
	if runtimeMount.Alias != "runtime" || runtimeMount.Description != "" || runtimeMount.LunaName != "Legacy Desk" {
		t.Fatalf("legacy runtime mount was not backfilled: %#v", runtimeMount)
	}
	if rootMount.Alias != "root" {
		t.Fatalf("legacy root mount should use root alias: %#v", rootMount)
	}

	var migrationCount int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version=2`).Scan(&migrationCount); err != nil {
		t.Fatal(err)
	}
	if migrationCount != 1 {
		t.Fatalf("expected mount metadata migration marker, got %d", migrationCount)
	}
}

func TestRevokeInvalidatesPendingEnrollment(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enrollment, err := s.CreateLuna("revoked")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeLuna(enrollment.Luna.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnrollLuna(enrollment.Token, "public-key", "1", "darwin", "arm64"); err == nil {
		t.Fatal("expected revocation to invalidate pending enrollment")
	}
}

func TestRenameAndDeleteLuna(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	enrollment, err := s.CreateLuna("Desk")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateLuna("Other")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RenameLuna(enrollment.Luna.ID, "  Workstation  "); err != nil {
		t.Fatal(err)
	}
	renamed, err := s.GetLuna(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	if renamed.Name != "Workstation" {
		t.Fatalf("expected trimmed Luna name, got %q", renamed.Name)
	}
	if err := s.RenameLuna(enrollment.Luna.ID, " "); err == nil {
		t.Fatal("expected empty Luna name to be rejected")
	}
	if err := s.RenameLuna(other.Luna.ID, "workstation"); err == nil {
		t.Fatal("expected case-insensitive Luna uniqueness")
	}
	if err := s.DeleteLuna(enrollment.Luna.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetLuna(enrollment.Luna.ID); err == nil {
		t.Fatal("expected deleted Luna to be absent")
	}
	var tokenCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM luna_enrollment_tokens WHERE luna_id=?`, enrollment.Luna.ID).Scan(&tokenCount); err != nil {
		t.Fatal(err)
	}
	if tokenCount != 0 {
		t.Fatalf("expected deleted Luna tokens to be removed, got %d", tokenCount)
	}
}

func TestDeleteLunaRejectsProjectMounts(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	enrollment, err := s.CreateLuna("Mounted")
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProject("Workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMount(project.ID, enrollment.Luna.ID, "/tmp/work", true, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLuna(enrollment.Luna.ID); !errors.Is(err, ErrLunaHasMounts) {
		t.Fatalf("expected mounted Luna deletion to be rejected, got %v", err)
	}
	if _, err := s.GetLuna(enrollment.Luna.ID); err != nil {
		t.Fatalf("mounted Luna should remain after rejected deletion: %v", err)
	}
}
