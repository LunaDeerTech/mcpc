package terra

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// This fixture uses a close-delimited HTTP body as well as a deliberately
// incomplete fixed-length body. A proxy must distinguish those two endings.
func TestTunnelResponseFixture(t *testing.T) {
	if os.Getenv("MCPC_TUNNEL_FIXTURE") != "1" {
		t.Skip("managed subprocess fixture")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("PORT"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.WriteFile("ready", nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			conn.Close()
			continue
		}
		switch req.URL.Path {
		case "/broken":
			fmt.Fprint(conn, "HTTP/1.0 200 OK\r\nContent-Length: 100\r\n\r\nhello")
		case "/finish":
			fmt.Fprint(conn, "HTTP/1.0 200 OK\r\nContent-Length: 0\r\n\r\n")
			conn.Close()
			return
		default:
			fmt.Fprint(conn, "HTTP/1.0 200 OK\r\n\r\nhello")
		}
		conn.Close()
	}
}

func TestManagedTunnelResponseAndLifecycle(t *testing.T) {
	httpServer := httptest.NewUnstartedServer(nil)
	base := "http://" + httpServer.Listener.Addr().String()
	s, err := New(Config{PublicURL: base, AdminPassword: "fixture", DataPath: filepath.Join(t.TempDir(), "data.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	httpServer.Config.Handler = s.Handler()
	httpServer.Start()
	defer httpServer.Close()
	project, err := s.store.CreateProject("local app")
	if err != nil {
		t.Fatal(err)
	}
	device, err := s.store.CreateLuna("local device")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	mount, err := s.store.AddMountWithMetadata(project.ID, device.Luna.ID, dir, "app", "", false, false, true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	client := computerTestClient(t, s, project.ID, &auth.Claims{Scopes: map[string]bool{"commands.execute": true, "tunnels.manage": true}})
	makeArgs := func(processID string) map[string]any {
		return map[string]any{"mount_id": mount.ID, "process_id": processID}
	}
	callComputerTestTool(t, client, "create_tunnel", makeArgs("absent"), "LUNA_OFFLINE")
	ctx, cancel := context.WithCancel(t.Context())
	agent, err := luna.Enroll(ctx, base, device.Token, filepath.Join(t.TempDir(), "identity.json"), "1.0.0")
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = agent.Run(ctx) }()
	defer func() { cancel(); <-done }()
	await := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			if ok() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s", what)
	}
	await("Luna connection", func() bool { return s.broker.Online(device.Luna.ID) })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := "exec '" + strings.ReplaceAll(exe, "'", "'\\''") + "' -test.run=^TestTunnelResponseFixture$"
	if runtime.GOOS == "windows" {
		cmd = fmt.Sprintf(`"%s" -test.run=^TestTunnelResponseFixture$`, exe)
	}
	start := callComputerTestTool(t, client, "start_process", map[string]any{"mount_id": mount.ID, "command": cmd,
		"env": map[string]string{"MCPC_TUNNEL_FIXTURE": "1"}}, "")
	var process protocol.ProcessInfo
	parse := func(v any, out any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
	}
	parse(start.StructuredContent, &process)
	await("managed server readiness", func() bool { _, err := os.Stat(filepath.Join(dir, "ready")); return err == nil })
	var tunnel struct {
		URL string
		ID  string `json:"tunnel_id"`
	}
	parse(callComputerTestTool(t, client, "create_tunnel", makeArgs(process.ID), "").StructuredContent, &tunnel)
	httpClient := &http.Client{Timeout: 4 * time.Second}
	for _, path := range []string{"good", "broken", "finish"} {
		res, err := httpClient.Get(tunnel.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		got, readErr := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || (readErr != nil) != (path == "broken") || (path != "finish" && string(got) != "hello") {
			t.Fatalf("path %s: status=%d body=%q readErr=%v", path, res.StatusCode, got, readErr)
		}
	}
	await("automatic tunnel closure after natural exit", func() bool {
		result := callComputerTestTool(t, client, "list_tunnels", map[string]any{"mount_id": mount.ID}, "")
		var view struct{ Tunnels []struct{ Status string } }
		parse(result.StructuredContent, &view)
		return len(view.Tunnels) == 1 && view.Tunnels[0].Status == "closed"
	})
	// A stale target already absent on Luna must respond before the fallback
	// timeout used for older devices, even without a fresh process snapshot.
	stale, err := s.store.CreateTunnel(project.ID, mount.ID, device.Luna.ID, "already-ended", process.Port, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	res, err := httpClient.Get(base + "/tunnel/" + stale.Secret + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusGone {
		t.Fatalf("missing target returned %s", res.Status)
	}
}
