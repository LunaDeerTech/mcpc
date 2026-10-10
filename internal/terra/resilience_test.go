package terra

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPAuditDoesNotBlockResponseOnOccupiedDatabase(t *testing.T) {
	for _, disconnected := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnected=%t", disconnected), func(t *testing.T) {
			server, err := New(Config{PublicURL: "http://localhost", AdminPassword: "secret", DataPath: filepath.Join(t.TempDir(), "mcpc.db")})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			// Hold the sole connection: audit persistence must not extend a completed
			// tool call indefinitely, and a disconnected client must still be audited.
			conn, err := server.store.DB().Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if disconnected {
				cancel()
			}
			handler := server.auditMCPMiddleware("project")(func(context.Context, string, mcp.Request) (mcp.Result, error) {
				return &mcp.CallToolResult{}, nil
			})
			done := make(chan error, 1)
			go func() {
				_, err := handler(ctx, "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "list_mounts"}})
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("completed MCP call waited for audit database connection")
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			flushCtx, flushCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer flushCancel()
			if err := server.flushAudit(flushCtx); err != nil {
				t.Fatal(err)
			}
			page, err := server.store.ListAuditEvents(store.AuditQuery{ProjectID: "project"})
			if err != nil || page.Total != 1 {
				t.Fatalf("call audit was lost: total=%d err=%v", page.Total, err)
			}
		})
	}
}

func TestReadinessTimesOutOnOccupiedDatabaseAndRecovers(t *testing.T) {
	server, err := New(Config{PublicURL: "http://localhost", AdminPassword: "secret", DataPath: filepath.Join(t.TempDir(), "mcpc.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	conn, err := server.store.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	live := httptest.NewRecorder()
	server.Handler().ServeHTTP(live, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if live.Code != http.StatusOK {
		t.Fatalf("process liveness: %d", live.Code)
	}
	ready := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.Handler().ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		close(done)
	}()
	select {
	case <-done:
		if ready.Code != http.StatusServiceUnavailable {
			t.Fatalf("occupied database readiness: %d %s", ready.Code, ready.Body.String())
		}
	case <-time.After(4 * time.Second):
		_ = conn.Close()
		<-done
		t.Fatal("readiness did not apply its own database timeout")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	recovered := httptest.NewRecorder()
	server.Handler().ServeHTTP(recovered, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recovered.Code != http.StatusOK {
		t.Fatalf("released database readiness: %d %s", recovered.Code, recovered.Body.String())
	}
}

func TestAuditShutdownDrainsAndAcceptsConcurrentCompletion(t *testing.T) {
	t.Run("drain", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mcpc.db")
		server, err := New(Config{PublicURL: "http://localhost", AdminPassword: "secret", DataPath: path})
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		for range 16 {
			server.enqueueAudit(store.AuditRecord{Method: "tools/list", Outcome: "ok"})
		}
		if err := server.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		page, err := db.ListAuditEvents(store.AuditQuery{})
		if err != nil || page.Total != 16 {
			t.Fatalf("graceful shutdown lost queued events: total=%d err=%v", page.Total, err)
		}
	})
	t.Run("concurrent_completion", func(t *testing.T) {
		server, err := New(Config{PublicURL: "http://localhost", AdminPassword: "secret", DataPath: filepath.Join(t.TempDir(), "mcpc.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				<-start
				for range 32 {
					server.enqueueAudit(store.AuditRecord{Method: "tools/call", Outcome: "ok"})
				}
			})
		}
		close(start)
		if err := server.Close(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		// HTTP shutdown can time out while a tool is still completing. Its
		// final audit event must not send to a closed channel and panic.
		server.enqueueAudit(store.AuditRecord{Method: "tools/call", Outcome: "error"})
	})
}
