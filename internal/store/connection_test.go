package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Cancel an actual transaction as an OAuth request disconnect can do. Drivers
// with session validation may safely retain this connection after rollback;
// discard it explicitly in that case so the test still exercises replacement.
func cancelStoreTransaction(t *testing.T, s *Store) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer tx.Rollback()
	cancel()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for s.DB().Stats().InUse != 0 {
		select {
		case <-timer.C:
			t.Fatalf("canceled transaction did not release its connection: %+v", s.DB().Stats())
		case <-ticker.C:
		}
	}
	if s.DB().Stats().OpenConnections == 0 {
		return
	}
	conn, err := s.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("discard retained connection: %v", err)
	}
}

func TestConnectionReplacementPreservesSettingsAndForeignKeys(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	project, err := s.CreateProject("replacement")
	if err != nil {
		t.Fatal(err)
	}
	const tokenHash = "replacement-token-hash"
	if err := s.ReplaceMCPToken(context.Background(), project.ID, tokenHash, "files.read", time.Now()); err != nil {
		t.Fatal(err)
	}
	cancelStoreTransaction(t, s)
	for name, want := range map[string]int{"foreign_keys": 1, "busy_timeout": 2000, "synchronous": 1} {
		var got int
		if err := s.DB().QueryRow("PRAGMA " + name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("replacement connection %s = %d, want %d", name, got, want)
		}
	}
	if err := s.DeleteProject(project.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FindMCPTokenByHash(context.Background(), tokenHash); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleting a project must still remove its bearer token after cancellation: %v", err)
	}
}

func TestConnectionReplacementWaitsForTemporaryWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcpc.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cancelStoreTransaction(t, s)

	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO projects(id,name,created_at) VALUES('holder','holder','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.RecordMCPEventContext(ctx, AuditRecord{Method: "tools/list", Outcome: "ok"})
	}()
	select {
	case err := <-done:
		t.Fatalf("write returned before temporary lock was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("write failed after temporary lock was released: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("write did not recover after temporary lock was released")
	}
}

func TestMCPStoreOperationsCancelWhileWaitingForConnection(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	project, err := s.CreateProject("connection wait")
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := s.CreateLuna("connection wait")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := s.AddMount(project.ID, enrollment.Luna.ID, "/tmp/connection-wait", true, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	tunnel, err := s.CreateTunnel(project.ID, mount.ID, enrollment.Luna.ID, "process", 8080, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	operations := []struct {
		name string
		run  func(context.Context) error
	}{
		{"get_luna", func(ctx context.Context) error { _, err := s.GetLunaContext(ctx, enrollment.Luna.ID); return err }},
		{"get_mount", func(ctx context.Context) error { _, err := s.GetMountContext(ctx, mount.ID); return err }},
		{"list_mounts", func(ctx context.Context) error { _, err := s.ListMountsContext(ctx, project.ID); return err }},
		{"create_tunnel", func(ctx context.Context) error {
			_, err := s.CreateTunnelContext(ctx, project.ID, mount.ID, enrollment.Luna.ID, "new-process", 8081, time.Now().Add(time.Hour))
			return err
		}},
		{"get_tunnel", func(ctx context.Context) error { _, err := s.GetTunnelContext(ctx, tunnel.ID); return err }},
		{"list_tunnels", func(ctx context.Context) error { _, err := s.ListTunnelsContext(ctx, project.ID); return err }},
		{"close_tunnel", func(ctx context.Context) error { return s.CloseTunnelContext(ctx, tunnel.ID) }},
		{"close_process_tunnels", func(ctx context.Context) error {
			return s.CloseTunnelsForProcessContext(ctx, project.ID, mount.ID, tunnel.ProcessID)
		}},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- operation.run(ctx) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("waiting for the occupied connection should honor the deadline: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("operation ignored its deadline while waiting for the occupied connection")
			}
		})
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	for _, operation := range operations {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := operation.run(ctx)
		cancel()
		if err != nil {
			t.Errorf("%s did not recover after the connection was released: %v", operation.name, err)
		}
	}
}

func TestOpenSQLitePaths(t *testing.T) {
	for _, name := range []string{"plain", "special", "file_uri", "memory", "memory_query", "memory_uri"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			filePath := filepath.Join(dir, "nested", "mcpc.db")
			path := filePath
			switch name {
			case "special":
				filename := "hash#percent% plus+空间.db"
				if filepath.Separator != '\\' {
					filename = "query?" + filename
				}
				filePath = filepath.Join(dir, filename)
				path = filePath
			case "file_uri":
				uriPath := filepath.ToSlash(filePath)
				if !strings.HasPrefix(uriPath, "/") {
					uriPath = "/" + uriPath
				}
				path = (&url.URL{Scheme: "file", Path: uriPath, RawQuery: "cache=private"}).String()
			case "memory":
				path, filePath = ":memory:", ""
			case "memory_query":
				path, filePath = ":memory:?cache=private", ""
			case "memory_uri":
				path, filePath = "file:store-connection-test?mode=memory&cache=shared", ""
			}
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			project, err := s.CreateProject("path test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetProject(project.ID); err != nil {
				t.Fatal(err)
			}
			if filePath != "" {
				if _, err := os.Stat(filePath); err != nil {
					t.Fatalf("database was not created at the requested filename: %v", err)
				}
			}
		})
	}
}
