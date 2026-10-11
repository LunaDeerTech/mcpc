package terra

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestMCPRemainsAvailableAfterDatabaseQueryCancellations(t *testing.T) {
	previousProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(previousProcs)
	s, err := New(Config{PublicURL: "http://localhost", AdminPassword: "test", DataPath: filepath.Join(t.TempDir(), "interrupt.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	httpServer := httptest.NewServer(s.Handler())
	t.Cleanup(httpServer.Close)
	project, err := s.store.CreateProject("query cancellation")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := s.auth.IssueMCPToken(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	checkAvailability := func() {
		t.Helper()
		// Use a fresh, live context for pruning: repeated SQLITE_INTERRUPT
		// with ctx.Err()==nil was the observed production failure.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.store.PruneAuditEventsContext(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
			t.Errorf("audit cleanup after query cancellation: %v (context=%v)", err, ctx.Err())
		}
		req, err := mcpConcurrencyRequest(context.Background(), httpServer.URL+"/mcp/"+project.ID, token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		var rpc struct {
			ID     int             `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result struct {
				Tools []json.RawMessage `json:"tools"`
			} `json:"result"`
		}
		decodeErr := json.Unmarshal(body, &rpc)
		if response.StatusCode != http.StatusOK || readErr != nil || decodeErr != nil || len(rpc.Error) != 0 || rpc.ID != 1 || len(rpc.Result.Tools) == 0 {
			t.Fatalf("MCP unavailable after query cancellation: status=%d read=%v decode=%v body=%.500s", response.StatusCode, readErr, decodeErr, body)
		}
		response, err = client.Get(httpServer.URL + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		_, readErr = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || readErr != nil {
			t.Fatalf("readiness unavailable after query cancellation: status=%d error=%v", response.StatusCode, readErr)
		}
	}
	checkAvailability()
	canceled := 0
	for i := 0; i < 2000; i++ {
		// Exercise the same project lookup used by MCP authentication. Short
		// deadlines target the driver's row-return/cancellation race, without
		// replacing the driver or manufacturing SQLite errors.
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(1+i%25)*time.Microsecond)
		_, err := s.store.GetProjectContext(ctx, project.ID)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			canceled++
		} else if err != nil {
			checkAvailability()
			t.Fatalf("unexpected query failure at iteration %d: %v", i, err)
		}
		if i%100 == 99 {
			checkAvailability()
		}
	}
	if canceled == 0 {
		t.Fatal("test did not exercise query cancellation")
	}
	t.Logf("2000 database queries, %d cancellations; audit, MCP HTTP and readiness remain usable without restarting", canceled)
}
