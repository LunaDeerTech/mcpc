package terra

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	lunaclient "github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

func TestScopedToolAndResourceDiscovery(t *testing.T) {
	ctx := t.Context()
	httpServer := httptest.NewUnstartedServer(nil)
	base := "http://" + httpServer.Listener.Addr().String()
	s, err := New(Config{PublicURL: base, AdminPassword: "test-secret", DataPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	httpServer.Config.Handler = s.Handler()
	httpServer.Start()
	defer httpServer.Close()
	project, err := s.store.CreateProject("discovery")
	if err != nil {
		t.Fatal(err)
	}
	enroll, err := s.store.CreateLuna("workstation")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	mount, err := s.store.AddMount(project.ID, enroll.Luna.ID, root, true, true, true, false)
	if err != nil {
		t.Fatal(err)
	}
	// This mount must stay out of both the read-only and execute-only listings.
	if _, err := s.store.AddMount(project.ID, enroll.Luna.ID, t.TempDir(), false, true, false, false); err != nil {
		t.Fatal(err)
	}
	agent, err := lunaclient.Enroll(ctx, base, enroll.Token, filepath.Join(t.TempDir(), "luna.json"), "test")
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- agent.Run(childCtx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Luna did not stop")
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !s.broker.Online(enroll.Luna.ID) {
		if time.Now().After(deadline) {
			t.Fatal("Luna did not connect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, tc := range []struct {
		scope   string
		tools   []string
		execute bool
	}{
		{"files.read", []string{"list_directory", "list_mounts", "read_file", "search_files", "stat_path"}, false},
		{"commands.execute", []string{"list_mounts", "list_processes", "read_process_output", "run_command", "start_process", "stop_process"}, true},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			token, _, err := s.auth.IssueMCPToken(project.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.store.ReplaceMCPToken(ctx, project.ID, store.HashSecret(token), tc.scope, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			h := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token, TokenType: "Bearer"}))
			defer h.CloseIdleConnections()
			client, err := mcp.NewClient(&mcp.Implementation{Name: "discovery-test", Version: "test"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: base + "/mcp/" + project.ID, HTTPClient: h, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			listed, err := client.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var tools []string
			for _, tool := range listed.Tools {
				tools = append(tools, tool.Name)
				if projectToolOutputs[tool.Name] != nil && tool.OutputSchema == nil {
					t.Errorf("%s missing advertised output schema", tool.Name)
				}
			}
			slices.Sort(tools)
			if !slices.Equal(tools, tc.tools) {
				t.Fatalf("tools for %s: got %v, want %v", tc.scope, tools, tc.tools)
			}
			res := callComputerTestTool(t, client, "list_mounts", map[string]any{}, "")
			raw, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			var out toolMountList
			if err := json.Unmarshal(raw, &out); err != nil || out.ProjectID != project.ID || len(out.Mounts) != 1 {
				t.Fatalf("unexpected mount list %s (%v)", raw, err)
			}
			m := out.Mounts[0]
			if m.MountID != mount.ID || !m.Online || m.OS != runtime.GOOS || m.Read == tc.execute || m.Execute != tc.execute || m.Write || m.HTTPFetch || m.Tunnel || m.ComputerUse || (m.Shell != "") != tc.execute {
				t.Fatalf("mount capabilities do not match the credential: %+v", m)
			}
			if (client.InitializeResult().Capabilities.Resources != nil) == tc.execute {
				t.Fatalf("resource discovery advertised for wrong scopes: %s", tc.scope)
			}
			if tc.execute {
				// An execution-only client can use the ID it just discovered.
				callComputerTestTool(t, client, "list_processes", map[string]any{"mount_id": m.MountID}, "")
				return
			}
			templates, err := client.ListResourceTemplates(ctx, nil)
			if err != nil || len(templates.ResourceTemplates) != 1 {
				t.Fatalf("resource templates: %+v %v", templates, err)
			}
			if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "sub", "note.txt"), []byte("complete"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "sub", "note.txt#draft"), []byte("draft"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "big.txt"), bytes.Repeat([]byte("x"), (1<<20)+1), 0600); err != nil {
				t.Fatal(err)
			}
			prefix := "mcpc://mount/" + m.MountID + "/"
			for _, path := range []string{"sub/note.txt", "sub%2Fnote.txt"} {
				res, err := client.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefix + path})
				if err != nil || len(res.Contents) != 1 || res.Contents[0].Text != "complete" {
					t.Fatalf("nested resource %s: %+v %v", path, res, err)
				}
			}
			draft, err := client.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefix + "sub/note.txt%23draft"})
			if err != nil || len(draft.Contents) != 1 || draft.Contents[0].Text != "draft" {
				t.Fatalf("escaped filename read: %+v %v", draft, err)
			}
			if _, err := client.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefix + "sub/note.txt#draft"}); err == nil {
				t.Fatal("a URI with an unescaped fragment incorrectly returned the base file")
			}
			if _, err := client.ReadResource(ctx, &mcp.ReadResourceParams{URI: prefix + "big.txt"}); err == nil || !strings.Contains(err.Error(), "RESOURCE_TOO_LARGE") {
				t.Fatalf("expected paged-read guidance for oversized resource, got %v", err)
			}
		})
	}
}

func TestToolOutputSchemasAcceptOlderLuna(t *testing.T) {
	for tool, result := range map[string]string{
		"read_file":     `{"path":"hello","size":2,"encoding":"utf8","content":"ok","sha256":"digest"}`,
		"run_command":   `{"exit_code":0,"stdout":"ok","future_metadata":"ok"}`,
		"start_process": `{"id":"p","project_id":"project","mount_id":"m","command":"echo","pid":10,"started_at":"2025-02-01T15:00:00Z","running":true}`,
		"http_fetch":    `{"status_code":200,"encoding":"utf8","content":"ok"}`,
	} {
		t.Run(tool, func(t *testing.T) {
			resolved, err := projectToolOutputs[tool].Resolve(nil)
			if err != nil {
				t.Fatal(err)
			}
			var payload any
			if err := json.Unmarshal([]byte(result), &payload); err != nil {
				t.Fatal(err)
			}
			if err := resolved.Validate(payload); err != nil {
				t.Errorf("older response rejected: %v", err)
			}
		})
	}
}
