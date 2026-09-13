package terra

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lunaclient "github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// Exercise the public HTTP MCP route, authenticated reverse WebSocket, actual
// Luna runtime and filesystem together. A mocked agent would miss corruption
// between a successful tool response and the bytes saved on disk.
func TestMCPPatchRoundTripThroughLuna(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	publicURL := "http://" + listener.Addr().String()
	server, err := New(Config{PublicURL: publicURL, AdminPassword: "test-secret", DataPath: filepath.Join(t.TempDir(), "mcpc.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	httpServer := &http.Server{Handler: server.Handler()}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })

	project, err := server.store.CreateProject("Patch regression")
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := server.store.CreateLuna("Patch test Luna")
	if err != nil {
		t.Fatal(err)
	}
	client, err := lunaclient.Enroll(context.Background(), publicURL, enrollment.Token, filepath.Join(t.TempDir(), "luna.json"), "patch-test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("Luna client did not stop")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for !server.broker.Online(enrollment.Luna.ID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !server.broker.Online(enrollment.Luna.ID) {
		t.Fatal("Luna did not connect")
	}
	root := t.TempDir()
	mount, err := server.store.AddMountWithMetadata(project.ID, enrollment.Luna.ID, root, "source", "Patch fixtures", true, true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := server.auth.IssueMCPTokenContext(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(httpClient.CloseIdleConnections)
	requestID := 0
	callMCP := func(t *testing.T, method string, params any) json.RawMessage {
		t.Helper()
		requestID++
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": requestID, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, publicURL+"/mcp/"+project.ID, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		response, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s error=%v", method, response.StatusCode, data, err)
		}
		var rpc struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &rpc); err != nil || len(rpc.Error) > 0 || len(rpc.Result) == 0 {
			t.Fatalf("%s: invalid JSON-RPC result %s (error: %v)", method, data, err)
		}
		return rpc.Result
	}
	callMCP(t, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "patch-test", "version": "test"}})
	callTool := func(t *testing.T, name string, arguments any, wantError bool) json.RawMessage {
		t.Helper()
		raw := callMCP(t, "tools/call", map[string]any{"name": name, "arguments": arguments})
		var result struct {
			StructuredContent json.RawMessage `json:"structuredContent"`
			IsError           bool            `json:"isError"`
		}
		if err := json.Unmarshal(raw, &result); err != nil || result.IsError != wantError {
			t.Fatalf("%s: unexpected tool result %s (error: %v)", name, raw, err)
		}
		return result.StructuredContent
	}
	readFile := func(t *testing.T) protocol.FileResult {
		t.Helper()
		raw := callTool(t, "read_file", map[string]any{"mount_id": mount.ID, "path": "sample.txt"}, false)
		var result protocol.FileResult
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatalf("invalid read_file result: %s (%v)", raw, err)
		}
		return result
	}
	for _, ending := range []string{"\n", "\r\n"} {
		t.Run("line_ending_"+hex.EncodeToString([]byte(ending)), func(t *testing.T) {
			original := strings.ReplaceAll("class Demo {\n\told();\n}\n", "\n", ending)
			want := strings.ReplaceAll("class Demo {\n\tfirst();\n\n\tsecond();\n}\n", "\n", ending)
			for _, name := range []string{"sample.txt", "other.txt"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(original), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := readFile(t)
			if before.Content != original {
				t.Fatalf("read_file changed source bytes: %q", before.Content)
			}
			patch := "*** Begin Patch\n*** Update File: sample.txt\n@@\n class Demo {\n-\told();\n+\tfirst();\n+\n+\tsecond();\n }\n*** End Patch"
			args := map[string]any{"mount_id": mount.ID, "patch": patch, "expected_sha256": before.SHA256}
			raw := callTool(t, "apply_patch", args, false)
			var patched struct{ Path, SHA256 string }
			if err := json.Unmarshal(raw, &patched); err != nil {
				t.Fatal(err)
			}
			after := readFile(t)
			sum := sha256.Sum256([]byte(want))
			if after.Content != want || after.SHA256 != hex.EncodeToString(sum[:]) || patched.SHA256 != after.SHA256 || patched.Path != "sample.txt" {
				t.Fatalf("MCP round trip mismatch: patch=%s read=%#v want=%q", raw, after, want)
			}
			callTool(t, "apply_patch", args, true) // stale optimistic-lock hash
			args["expected_sha256"] = after.SHA256
			args["patch"] = "*** Update File: sample.txt\n@@\n-\tfirst();\n+\tchanged();\n*** Update File: other.txt\n@@\n-\told();\n+\tchanged();"
			callTool(t, "apply_patch", args, true)
			if result := readFile(t); result.Content != want || result.SHA256 != after.SHA256 {
				t.Fatalf("rejected patch changed file: %#v", result)
			}
			for name, expected := range map[string]string{"sample.txt": want, "other.txt": original} {
				got, err := os.ReadFile(filepath.Join(root, name))
				if err != nil || string(got) != expected {
					t.Fatalf("disk bytes for %s: %q, want %q (error: %v)", name, got, expected, err)
				}
			}
		})
	}
}
