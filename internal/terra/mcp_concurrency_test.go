package terra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func mcpConcurrencyRequest(ctx context.Context, endpoint, token, body string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	req.Header.Set("Authorization", "Bearer "+token)
	return req, nil
}

// Each client deliberately reuses the same JSON-RPC ID. Stateless requests
// must remain isolated even across projects and simultaneous tool calls.
func TestMCPConcurrentClientsRemainIsolated(t *testing.T) {
	s, err := New(Config{PublicURL: "http://localhost", AdminPassword: "test", DataPath: filepath.Join(t.TempDir(), "concurrent.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	httpServer := httptest.NewServer(s.Handler())
	t.Cleanup(httpServer.Close)
	const clientCount, callsPerClient = 16, 8
	type identity struct{ project, token string }
	identities := make([]identity, 2)
	for i := range identities {
		project, err := s.store.CreateProject(fmt.Sprintf("concurrent-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := s.auth.IssueMCPToken(project.ID)
		if err != nil {
			t.Fatal(err)
		}
		identities[i] = identity{project.ID, token}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	errors := make(chan error, clientCount)
	var wg sync.WaitGroup
	started := time.Now()
	for i := range clientCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 10 * time.Second}
			defer client.CloseIdleConnections()
			identity := identities[i%len(identities)]
			for range callsPerClient {
				req, err := mcpConcurrencyRequest(ctx, httpServer.URL+"/mcp/"+identity.project, identity.token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_mounts","arguments":{}}}`)
				if err != nil {
					errors <- err
					return
				}
				response, err := client.Do(req)
				if err != nil {
					errors <- err
					return
				}
				body, readErr := io.ReadAll(response.Body)
				_ = response.Body.Close()
				var rpc struct {
					ID     int `json:"id"`
					Result struct {
						IsError           bool `json:"isError"`
						StructuredContent struct {
							ProjectID string `json:"project_id"`
						} `json:"structuredContent"`
					} `json:"result"`
				}
				decodeErr := json.Unmarshal(body, &rpc)
				if readErr != nil || decodeErr != nil || response.StatusCode != http.StatusOK || rpc.ID != 1 || rpc.Result.IsError || rpc.Result.StructuredContent.ProjectID != identity.project {
					errors <- fmt.Errorf("client %d: status=%d read=%v decode=%v response=%s", i, response.StatusCode, readErr, decodeErr, body)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	t.Logf("%d concurrent clients, %d calls completed in %s", clientCount, clientCount*callsPerClient, time.Since(started))
}

// The SDK detaches its method contexts from the HTTP request context and its
// graceful session Close waits for methods to finish. Restore cancellation in
// the application so disconnects cannot leave dispatches running for 15 minutes.
func TestMCPHTTPDisconnectCancelsLunaDispatch(t *testing.T) {
	s, project, desktop, publicURL, private := newComputerTestServer(t)
	lunaID := desktop.LunaID
	mount, err := s.store.AddMount(project.ID, lunaID, "/files", true, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	conn := connectTestAgent(t, s, publicURL, lunaID, private)
	t.Cleanup(func() { _ = conn.CloseNow() })
	token, _, err := s.auth.IssueMCPToken(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requestBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"mount_id":%q,"path":"blocked.txt"}}}`, mount.ID)
	req, err := mcpConcurrencyRequest(ctx, publicURL+"/mcp/"+project.ID, token, requestBody)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	clientDone := make(chan error, 1)
	go func() {
		response, err := client.Do(req)
		if response != nil {
			_ = response.Body.Close()
		}
		clientDone <- err
	}()
	var dispatched protocol.Envelope
	for dispatched.Type != protocol.TypeRequest {
		dispatched, err = readTestEnvelope(conn, 2*time.Second)
		if err != nil {
			t.Fatalf("read dispatched request: %v", err)
		}
	}
	if dispatched.Operation != "read_file" {
		t.Fatalf("unexpected dispatch: %#v", dispatched)
	}
	cancel()
	select {
	case err := <-clientDone:
		if err == nil {
			t.Error("disconnected MCP request unexpectedly succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP client did not cancel")
	}
	// Read has its own deadline, so failure also closes the fake agent and
	// releases the otherwise orphaned server dispatch during test cleanup.
	for {
		envelope, err := readTestEnvelope(conn, time.Second)
		if err != nil {
			t.Fatalf("HTTP disconnect did not cancel Luna dispatch: %v", err)
		}
		if envelope.Type == protocol.TypeCancel && envelope.RequestID == dispatched.RequestID {
			break
		}
	}
	// Ensure the cancellation only ends the pending request and the shared
	// Luna connection stays available to other clients.
	if !s.broker.Online(lunaID) {
		t.Error("canceling one request disconnected the shared Luna")
	}
	for range 4 {
		req, err := mcpConcurrencyRequest(context.Background(), publicURL+"/mcp/"+project.ID, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_mounts","arguments":{}}}`)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatalf("call following cancellation: %v", err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(body), project.ID) || strings.Contains(string(body), `"isError":true`) {
			t.Fatalf("call following cancellation: status=%d read=%v body=%s", response.StatusCode, err, body)
		}
	}
}

func TestMCPHTTPRequestContextPreservesBothLifetimes(t *testing.T) {
	for _, source := range []string{"http", "sdk", "already-canceled-http"} {
		t.Run(source, func(t *testing.T) {
			requestCtx, cancelRequest := context.WithCancel(context.Background())
			defer cancelRequest()
			type metadataKey struct{}
			sdkCtx, cancelSDK := context.WithCancel(context.WithValue(context.Background(), metadataKey{}, "sdk-metadata"))
			defer cancelSDK()
			if source == "already-canceled-http" {
				cancelRequest()
			}
			handler := mcpHTTPRequestContext(requestCtx)(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
				if ctx.Value(metadataKey{}) != "sdk-metadata" {
					t.Error("lost SDK request metadata")
				}
				if source == "already-canceled-http" && ctx.Err() == nil {
					t.Error("started an already-canceled HTTP request with a live context")
				}
				if source == "sdk" {
					cancelSDK()
				} else {
					cancelRequest()
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Second):
					return nil, errors.New("cancellation was not propagated")
				}
			})
			if _, err := handler(sdkCtx, "tools/call", nil); !errors.Is(err, context.Canceled) {
				t.Errorf("cancellation error: %v", err)
			}
		})
	}
	t.Run("deadline", func(t *testing.T) {
		deadline := time.Now().Add(30 * time.Millisecond)
		requestCtx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		handler := mcpHTTPRequestContext(requestCtx)(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
			if actual, ok := ctx.Deadline(); !ok || !actual.Equal(deadline) {
				t.Errorf("lost HTTP deadline: got %v, %v; want %v", actual, ok, deadline)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
				return nil, errors.New("deadline did not cancel method")
			}
		})
		if _, err := handler(context.Background(), "tools/call", nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("HTTP deadline did not end method with a timeout: %v", err)
		}
	})
}
