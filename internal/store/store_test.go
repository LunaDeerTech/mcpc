package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestMCPTokenPersistenceRotationRevocationAndCascade(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	project, err := s.CreateProject("Bearer token project")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.MCPTokenCreatedAt(ctx, project.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("new project should not have a bearer token: %v", err)
	}

	createdAt := time.Date(2026, 9, 11, 1, 2, 3, 0, time.UTC)
	firstRaw := "mcpc_pat_first-secret"
	firstHash := HashSecret(firstRaw)
	if err := s.ReplaceMCPToken(ctx, project.ID, firstHash, "files.read files.write", createdAt); err != nil {
		t.Fatal(err)
	}
	record, err := s.FindMCPTokenByHash(ctx, firstHash)
	if err != nil {
		t.Fatal(err)
	}
	if record.ProjectID != project.ID || record.Scope != "files.read files.write" || !record.CreatedAt.Equal(createdAt) {
		t.Fatalf("unexpected bearer token record: %#v", record)
	}
	var persistedHash string
	if err := s.DB().QueryRow(`SELECT token_hash FROM mcp_tokens WHERE project_id=?`, project.ID).Scan(&persistedHash); err != nil {
		t.Fatal(err)
	}
	if persistedHash != firstHash || persistedHash == firstRaw {
		t.Fatalf("bearer token must be persisted as a hash: %q", persistedHash)
	}

	secondRaw := "mcpc_pat_second-secret"
	secondHash := HashSecret(secondRaw)
	secondCreatedAt := createdAt.Add(time.Minute)
	if err := s.ReplaceMCPToken(ctx, project.ID, secondHash, "files.read", secondCreatedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FindMCPTokenByHash(ctx, firstHash); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rotation should invalidate the old hash: %v", err)
	}
	record, err = s.FindMCPTokenByHash(ctx, secondHash)
	if err != nil || record.ProjectID != project.ID || record.Scope != "files.read" || !record.CreatedAt.Equal(secondCreatedAt) {
		t.Fatalf("rotation did not persist the new token: record=%#v err=%v", record, err)
	}

	if err := s.RevokeMCPToken(ctx, project.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FindMCPTokenByHash(ctx, secondHash); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("revocation should remove the active token: %v", err)
	}
	if err := s.RevokeMCPToken(ctx, project.ID); err != nil {
		t.Fatalf("revocation should be idempotent: %v", err)
	}

	if err := s.ReplaceMCPToken(ctx, project.ID, secondHash, "files.read", secondCreatedAt); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(project.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM mcp_tokens WHERE project_id=?`, project.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("project deletion should cascade to bearer tokens, got %d", count)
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
CREATE TABLE oauth_tokens (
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
INSERT INTO oauth_tokens(token_hash, token_type, client_id, resource, scope, expires_at, refresh_hash, refresh_expires_at)
VALUES('legacy-access', 'Bearer', 'legacy-client', 'legacy-resource', 'files.read', '2099-01-01T00:00:00Z', 'legacy-refresh', '2099-01-01T00:00:00Z');
CREATE TABLE audit_events (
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
INSERT INTO audit_events(id, created_at, project_id, mount_id, tool, outcome, code, duration_ms, bytes)
VALUES('legacy-audit', '2026-09-09T00:00:00Z', 'legacy-project', 'legacy-runtime', 'read_file', 'ok', '', 12, 34);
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
	if runtimeMount.CanComputer || rootMount.CanComputer {
		t.Fatal("migration must not enable desktop access on existing mounts")
	}
	var legacyScope string
	if err := s.DB().QueryRow(`SELECT scope FROM oauth_tokens WHERE token_hash='legacy-access'`).Scan(&legacyScope); err != nil || legacyScope != "files.read" {
		t.Fatalf("migration changed legacy OAuth scopes: %q, %v", legacyScope, err)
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
	var auditMigrationCount int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version=4`).Scan(&auditMigrationCount); err != nil {
		t.Fatal(err)
	}
	if auditMigrationCount != 1 {
		t.Fatalf("expected audit migration marker, got %d", auditMigrationCount)
	}
	var refreshGraceUntil string
	if err := s.DB().QueryRow(`SELECT refresh_grace_until FROM oauth_tokens WHERE token_hash='legacy-access'`).Scan(&refreshGraceUntil); err != nil {
		t.Fatal(err)
	}
	if refreshGraceUntil != "" {
		t.Fatalf("legacy OAuth token should remain unmodified after migration: %q", refreshGraceUntil)
	}
	var replayCount int
	if err := s.DB().QueryRow(`SELECT refresh_replay_count FROM oauth_tokens WHERE token_hash='legacy-access'`).Scan(&replayCount); err != nil {
		t.Fatal(err)
	}
	if replayCount != 0 {
		t.Fatalf("legacy OAuth replay count should start at zero: %d", replayCount)
	}
	for _, version := range []int{7, 8, 9, 10} {
		var count int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version=?`, version).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("expected migration marker %d, got %d", version, count)
		}
	}
	auditPage, err := s.ListAuditEvents(AuditQuery{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if auditPage.Total != 1 || len(auditPage.Items) != 1 {
		t.Fatalf("legacy audit row was not preserved: %#v", auditPage)
	}
	audit := auditPage.Items[0]
	if audit.Method != "tools/call" || audit.Category != "business" || audit.OutputBytes != 34 || audit.InputBytes != 0 || audit.ProjectName != "Legacy Project" {
		t.Fatalf("legacy audit row was not backfilled compatibly: %#v", audit)
	}
}

func TestAuditEventsRetentionAndPagination(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	first, err := s.CreateProject("First Audit Project")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.CreateProject("Second Audit Project")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMCPEvent(AuditRecord{
		ProjectID: first.ID, Tool: "list_mounts", Method: "tools/call", Category: "business",
		Outcome: "ok", InputBytes: 15, OutputBytes: 42, InputSHA256: "input-hash", OutputSHA256: "output-hash", DiagnosticCode: "diagnostic", AuditQueueDelayMS: 7,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMCPEvent(AuditRecord{
		ProjectID: first.ID, Method: "initialize", Category: "handshake", Outcome: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMCPEvent(AuditRecord{
		ProjectID: second.ID, Tool: "read_file", Method: "tools/call", Category: "business",
		Outcome: "error", Code: "LUNA_OFFLINE", Duration: 1500 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMCPEvent(AuditRecord{
		ProjectID: second.ID, Method: "notifications/initialized", Category: "notification", Outcome: "ok",
	}); err != nil {
		t.Fatal(err)
	}

	pageOne, err := s.ListAuditEvents(AuditQuery{Page: 1, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if pageOne.Total != 4 || len(pageOne.Items) != 2 || !pageOne.HasNext || pageOne.Page != 1 || pageOne.PageSize != 2 {
		t.Fatalf("unexpected first audit page: %#v", pageOne)
	}
	pageTwo, err := s.ListAuditEvents(AuditQuery{Page: 2, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if pageTwo.Total != 4 || len(pageTwo.Items) != 2 || pageTwo.HasNext {
		t.Fatalf("unexpected second audit page: %#v", pageTwo)
	}
	filtered, err := s.ListAuditEvents(AuditQuery{ProjectID: first.ID, Category: "business", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if filtered.Total != 1 || len(filtered.Items) != 1 {
		t.Fatalf("project/category filter mismatch: %#v", filtered)
	}
	event := filtered.Items[0]
	if event.ProjectName != first.Name || event.InputBytes != 15 || event.OutputBytes != 42 || event.InputSHA256 != "input-hash" || event.OutputSHA256 != "output-hash" || event.DiagnosticCode != "diagnostic" || event.AuditQueueDelayMS != 7 {
		t.Fatalf("audit summary fields were not persisted: %#v", event)
	}
	if event.DurationMS != 0 {
		t.Fatalf("unexpected duration for zero duration event: %#v", event)
	}
	missing, err := s.ListAuditEvents(AuditQuery{ProjectID: "missing-project", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if missing.Items == nil || missing.Total != 0 || missing.HasNext {
		t.Fatalf("empty audit page should contain [] and no next page: %#v", missing)
	}

	if _, err := s.DB().Exec(`UPDATE audit_events SET created_at=? WHERE project_id=? AND category=?`, time.Now().UTC().Add(-31*24*time.Hour).Format(time.RFC3339Nano), first.ID, "handshake"); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneAuditEvents(time.Now().UTC().Add(-30 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	retained, err := s.ListAuditEvents(AuditQuery{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if retained.Total != 3 {
		t.Fatalf("retention cleanup removed the wrong rows: %#v", retained)
	}

	if err := s.DeleteProject(second.ID); err != nil {
		t.Fatal(err)
	}
	deletedProject, err := s.ListAuditEvents(AuditQuery{ProjectID: second.ID, Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if deletedProject.Total != 2 || deletedProject.Items[0].ProjectName != "已删除项目" {
		t.Fatalf("deleted project should remain visible in audit history: %#v", deletedProject)
	}
}

func TestContextCancellationStopsStoreOperations(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.GetProjectContext(ctx, "missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled project query should stop promptly: %v", err)
	}
	if err := s.RecordOAuthEventContext(ctx, AuditRecord{Method: "POST", Category: "oauth", Outcome: "ok"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled audit insert should stop promptly: %v", err)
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

func TestRotateLunaTokenInvalidatesDeviceCredentialAndKeepsMounts(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	enrollment, err := s.CreateLuna("Rotate Desk")
	if err != nil {
		t.Fatal(err)
	}
	const oldKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if _, err := s.EnrollLuna(enrollment.Token, oldKey, "1.0.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProject("Rotate Workspace")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := s.AddMount(project.ID, enrollment.Luna.ID, "/tmp/rotate-work", true, true, false, false)
	if err != nil {
		t.Fatal(err)
	}

	rotated, err := s.RotateLunaToken(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Token == "" {
		t.Fatal("rotation did not return a new enrollment token")
	}
	luna, err := s.GetLuna(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	if luna.PublicKey != "" {
		t.Fatalf("device credential should be invalidated, got public key %q", luna.PublicKey)
	}
	if luna.Revoked {
		t.Fatal("credential rotation must not revoke the Luna identity")
	}
	keptMount, err := s.GetMount(mount.ID)
	if err != nil {
		t.Fatalf("rotation should keep project mounts: %v", err)
	}
	if keptMount.LunaID != enrollment.Luna.ID {
		t.Fatalf("mount changed Luna after rotation: %#v", keptMount)
	}

	const newKey = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	if _, err := s.EnrollLuna(rotated.Token, newKey, "1.0.1", "linux", "amd64"); err != nil {
		t.Fatalf("new enrollment token should restore the same Luna: %v", err)
	}
	reenrolled, err := s.GetLuna(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reenrolled.PublicKey != newKey || reenrolled.ID != enrollment.Luna.ID {
		t.Fatalf("unexpected re-enrolled Luna: %#v", reenrolled)
	}
}

func TestWindowsMountPathsOnTerra(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enrollment, err := s.CreateLuna("Windows")
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProject("Windows files")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{`C:\Users\Alice\Projects`, `\\server\share\work`} {
		mount, err := s.AddMount(project.ID, enrollment.Luna.ID, path, true, false, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if mount.Path != path || (mount.Alias != "Projects" && mount.Alias != "work") {
			t.Fatalf("Windows mount: %#v", mount)
		}
	}
}

func TestComputerPermissionPersistenceAndRevocation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "computer.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	luna, err := s.CreateLuna("Desktop")
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProject("Desktop project")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.AddMount(project.ID, luna.Luna.ID, "/plain", true, false, false, false)
	if err != nil || plain.CanComputer {
		t.Fatalf("new mounts must default to no desktop access: %#v, %v", plain, err)
	}
	mount, err := s.AddMountWithMetadata(project.ID, luna.Luna.ID, "/desktop", "Desktop", "", false, false, false, false, false, true)
	if err != nil || !mount.CanComputer || mount.CanTunnel {
		t.Fatalf("desktop-only mount was not persisted: %#v, %v", mount, err)
	}
	if err := s.UpdateMount(mount.ID, "Renamed", "older client", false, false, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateMountPermissions(mount.ID, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	mounts, err := s.ListMounts(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, listed := range mounts {
		if listed.ID == mount.ID {
			found = true
			if !listed.CanComputer || listed.Alias != "Renamed" || !listed.CanRead {
				t.Fatalf("older clients or reopening lost desktop permission: %#v", listed)
			}
		}
	}
	if !found {
		t.Fatal("desktop mount was omitted from list")
	}
	if err := s.UpdateMount(mount.ID, "Renamed", "", true, false, false, false, false, false); err != nil {
		t.Fatal(err)
	}
	mount, err = s.GetMount(mount.ID)
	if err != nil || mount.CanComputer {
		t.Fatalf("explicit desktop revocation did not persist: %#v, %v", mount, err)
	}
}
