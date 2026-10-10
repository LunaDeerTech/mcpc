package terra

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type mcpLogBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *mcpLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *mcpLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func captureMCPLogs(t *testing.T) *mcpLogBuffer {
	t.Helper()
	buffer := new(mcpLogBuffer)
	previous := log.Writer()
	log.SetOutput(buffer)
	t.Cleanup(func() { log.SetOutput(previous) })
	return buffer
}

func newMCPDiagnosticsServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	s, err := New(Config{PublicURL: "http://localhost", AdminPassword: "test", DataPath: filepath.Join(t.TempDir(), "mcp.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	project, err := s.store.CreateProject("diagnostics")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := s.auth.IssueMCPToken(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	return s, project.ID, token
}

func TestMCPDiagnosticsCoversRejectedRequestsWithoutSecrets(t *testing.T) {
	logs := captureMCPLogs(t)
	s, projectID, token := newMCPDiagnosticsServer(t)
	for _, test := range []struct {
		name, method, path, bearer string
		status                     int
	}{
		{"unauthorized", http.MethodPost, "/mcp/" + projectID, "", http.StatusUnauthorized},
		{"invalid-token", http.MethodPost, "/mcp/" + projectID, "private-invalid-token", http.StatusUnauthorized},
		{"missing-project", http.MethodPost, "/mcp/missing", token, http.StatusNotFound},
		{"unknown-route", http.MethodPost, "/mcp/missing/extra", token, http.StatusNotFound},
		{"preflight", http.MethodOptions, "/mcp/" + projectID, "", http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(test.method, test.path+"?secret=private-query", strings.NewReader("private-body-tool-arguments"))
			req.Header.Set("X-Request-ID", "diagnostics-"+test.name)
			req.Header.Set("Authorization", "Bearer "+test.bearer)
			if test.method == http.MethodOptions {
				req.Header.Set("Origin", "https://chatgpt.com")
				req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			}
			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, req)
			if response.Code != test.status {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			requestID := response.Header().Get("X-Request-ID")
			if requestID != "diagnostics-"+test.name {
				t.Fatalf("missing request correlation: %q", requestID)
			}
			for _, field := range []string{fmt.Sprintf("request_id=%q", requestID), fmt.Sprintf("method=%q status=%d", test.method, test.status), "duration_ms=", "db_in_use=", "db_wait_count="} {
				if !strings.Contains(logs.String(), field) {
					t.Fatalf("missing field %q in logs: %s", field, logs.String())
				}
			}
		})
	}
	for _, secret := range []string{token, "private-invalid-token", "private-query", "private-body-tool-arguments", "Authorization"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("MCP diagnostics exposed %q", secret)
		}
	}
}

func TestMCPDiagnosticsPreservesFlushingAndOmitsResponseBody(t *testing.T) {
	logs := captureMCPLogs(t)
	s, _, _ := newMCPDiagnosticsServer(t)
	handler := middleware.RequestID(s.mcpDiagnosticsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("MCP diagnostics removed streaming support")
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("private-tool-result"))
		flusher.Flush()
	})))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/mcp/project", nil))
	if !response.Flushed || response.Code != http.StatusInternalServerError || response.Header().Get("X-Request-ID") == "" {
		t.Fatalf("response was not streamed with a request ID: %#v", response)
	}
	if strings.Contains(logs.String(), "private-tool-result") || !strings.Contains(logs.String(), "status=500") {
		t.Fatalf("invalid diagnostics: %s", logs.String())
	}
}

func TestMCPDiagnosticsCoversRecoveredPanic(t *testing.T) {
	logs := captureMCPLogs(t)
	s, _, _ := newMCPDiagnosticsServer(t)
	// Register a failing handler before authentication to exercise the global
	// diagnostics/Recoverer ordering used by the actual application router.
	s.Handler().(*chi.Mux).Post("/mcp/panic", func(http.ResponseWriter, *http.Request) {
		panic("test MCP panic")
	})
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/mcp/panic", nil))
	requestID := response.Header().Get("X-Request-ID")
	if response.Code != http.StatusInternalServerError || requestID == "" {
		t.Fatalf("unexpected recovered response: %d request_id=%q", response.Code, requestID)
	}
	if !strings.Contains(logs.String(), fmt.Sprintf("request_id=%q", requestID)) || !strings.Contains(logs.String(), "status=500") {
		t.Fatalf("recovered panic did not appear in request diagnostics: %s", logs.String())
	}
}

func TestMCPDiagnosticsReportsCanceledRequests(t *testing.T) {
	logs := captureMCPLogs(t)
	s, _, _ := newMCPDiagnosticsServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	handler := middleware.RequestID(s.mcpDiagnosticsMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		cancel()
	})))
	request := httptest.NewRequest(http.MethodPost, "/mcp/project", nil).WithContext(ctx)
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if !strings.Contains(logs.String(), "context_error=canceled") {
		t.Fatalf("request cancellation was not distinguishable from success: %s", logs.String())
	}
}

func TestMCPAuthDatabaseWaitIsBoundedAndRecovers(t *testing.T) {
	logs := captureMCPLogs(t)
	s, projectID, token := newMCPDiagnosticsServer(t)
	// Occupy the only SQLite connection. Concurrent clients must time out
	// rather than accumulating handlers waiting forever for authentication.
	conn, err := s.store.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	type result struct {
		response *httptest.ResponseRecorder
		duration time.Duration
	}
	const clients = 3
	done := make(chan result, clients)
	for range clients {
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/mcp/"+projectID, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			started := time.Now()
			s.Handler().ServeHTTP(response, req)
			done <- result{response, time.Since(started)}
		}()
	}
	timer := time.NewTimer(mcpAuthDatabaseTimeout + 3*time.Second)
	defer timer.Stop()
	for range clients {
		select {
		case result := <-done:
			if result.response.Code != http.StatusServiceUnavailable || result.response.Header().Get("Retry-After") != "1" {
				t.Fatalf("blocked database response: %d %s", result.response.Code, result.response.Body.String())
			}
			if result.duration < mcpAuthDatabaseTimeout-200*time.Millisecond {
				t.Fatalf("did not exercise database wait: %s", result.duration)
			}
		case <-timer.C:
			t.Fatal("MCP authentication remained blocked past its database timeout")
		}
	}
	if !strings.Contains(logs.String(), "context deadline exceeded") || !strings.Contains(logs.String(), "db_in_use=1") {
		t.Fatalf("missing database contention diagnostics: %s", logs.String())
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/mcp/"+projectID, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"diagnostics","version":"test"}}}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"serverInfo"`) {
		t.Fatalf("MCP failed to recover after releasing the connection: %d %s", response.Code, response.Body.String())
	}
}

func TestMCPAuthDatabaseErrorsAreNotInvalidTokens(t *testing.T) {
	for _, table := range []string{"oauth_tokens", "mcp_tokens"} {
		t.Run(table, func(t *testing.T) {
			logs := captureMCPLogs(t)
			s, projectID, token := newMCPDiagnosticsServer(t)
			if _, err := s.store.DB().Exec("DROP TABLE " + table); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/mcp/"+projectID, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, req)
			if response.Code != http.StatusServiceUnavailable || response.Header().Get("WWW-Authenticate") != "" || response.Header().Get("Retry-After") != "1" {
				t.Fatalf("database outage was presented as a token failure: %d %s", response.Code, response.Body.String())
			}
			if !strings.Contains(logs.String(), "stage=bearer") || !strings.Contains(logs.String(), "no such table") {
				t.Fatalf("original database error not logged: %s", logs.String())
			}
			if strings.Contains(logs.String(), token) || strings.Contains(response.Body.String(), table) {
				t.Fatal("diagnostics exposed a token or response exposed database internals")
			}
		})
	}
}

func TestMCPAuthDoesNotApplyDatabaseDeadlineToTools(t *testing.T) {
	s, projectID, token := newMCPDiagnosticsServer(t)
	router := chi.NewRouter()
	called := false
	router.With(s.mcpAuth).Post("/mcp/{project_id}", func(w http.ResponseWriter, r *http.Request) {
		called = true
		if err := r.Context().Err(); err != nil {
			t.Errorf("tool context was canceled with auth context: %v", err)
		}
		if _, ok := r.Context().Deadline(); ok {
			t.Error("database deadline leaked into tool execution")
		}
		if claims, ok := r.Context().Value(claimsContextKey{}).(*auth.Claims); !ok || claims.Resource != s.auth.ProjectResource(projectID) {
			t.Error("authenticated claims were not preserved")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp/"+projectID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if !called || response.Code != http.StatusNoContent {
		t.Fatalf("authenticated request did not reach tools: %d %s", response.Code, response.Body.String())
	}
}
