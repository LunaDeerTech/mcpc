package terra

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// Run only on a disposable test machine. An available desktop receives one
// pointer movement. All files, child processes, credentials and HTTP listeners
// belong to this test.
func TestNativeLunaTools(t *testing.T) {
	if os.Getenv("MCPC_TEST_NATIVE_TOOLS") != "1" {
		t.Skip("set MCPC_TEST_NATIVE_TOOLS=1 on a disposable runner")
	}
	ctx := t.Context()
	dir, mountDir := t.TempDir(), t.TempDir()
	name := "mcpc-luna"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary, config := filepath.Join(dir, name), filepath.Join(dir, "config.json")
	buildArgs := []string{"build", "-o", binary}
	if runtime.GOOS == "darwin" {
		buildArgs = append(buildArgs, "-tags", "computer_helper")
	}
	build := exec.CommandContext(ctx, "go", append(buildArgs, "./cmd/mcpc-luna")...)
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build native Luna: %v: %s", err, output)
	}
	httpServer := httptest.NewUnstartedServer(nil)
	base := "http://" + httpServer.Listener.Addr().String()
	s, err := New(Config{DataPath: filepath.Join(dir, "terra.db"), PublicURL: base, AdminPassword: "native-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	httpServer.Config.Handler = s.Handler()
	httpServer.Start()
	defer httpServer.Close()
	project, err := s.store.CreateProject("native tools")
	if err != nil {
		t.Fatal(err)
	}
	device, err := s.store.CreateLuna("native test")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := s.store.AddMountWithMetadata(project.ID, device.Luna.ID, mountDir, "fixture", "", true, true, true, true, true, true)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := s.auth.IssueMCPToken(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("Luna %s failed: %v: %.500s", args[0], err, out)
		}
		return out
	}
	run("enroll", "--config", config, "--terra", base, "--token", device.Token)
	run("start", "--config", config)
	defer func() {
		out, err := exec.Command(binary, "stop", "--config", config).CombinedOutput()
		if err != nil {
			t.Errorf("stop test Luna: %v: %s", err, out)
		}
	}()
	waitNative := func(description string, test func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !test() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", description)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitNative("authenticated background Luna", func() bool { return s.broker.Online(device.Luna.ID) })
	var state struct {
		Running bool
		PID     int
	}
	if err := json.Unmarshal(run("status", "--config", config, "--json"), &state); err != nil || !state.Running || state.PID == 0 {
		t.Fatal("background process missing", err)
	}
	// Drop just the enrolled agent's control connection and require a new
	// authenticated connection from the same still-running background process.
	s.broker.Disconnect(device.Luna.ID)
	waitNative("reconnect", func() bool { return s.broker.Online(device.Luna.ID) })
	var reconnected struct{ PID int }
	if err := json.Unmarshal(run("status", "--config", config, "--json"), &reconnected); err != nil || reconnected.PID != state.PID {
		t.Fatal("PID changed during reconnect", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "native-check", Version: "1"}, nil)
	h := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token, TokenType: "Bearer"}))
	h.Timeout = 30 * time.Second
	defer h.CloseIdleConnections()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: base + "/mcp/" + project.ID, HTTPClient: h, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	type args = map[string]any
	covered := map[string]bool{}
	call := func(name string, a args) *mcp.CallToolResult {
		t.Helper()
		if a == nil {
			a = args{}
		}
		switch name {
		case "list_mounts", "list_computers", "close_tunnel", "list_tunnels":
		default:
			a["mount_id"] = mount.ID
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: a})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			data, _ := json.Marshal(res.Content)
			t.Fatalf("%s failed: %.1000s", name, data)
		}
		covered[name] = true
		return res
	}
	asMap := func(r *mcp.CallToolResult) args {
		t.Helper()
		d, ok := r.StructuredContent.(map[string]any)
		if !ok {
			t.Fatalf("expected object, got %T", r.StructuredContent)
		}
		return d
	}
	contains := func(r *mcp.CallToolResult, marker string) {
		t.Helper()
		data, err := json.Marshal(r.StructuredContent)
		if err != nil || !bytes.Contains(data, []byte(marker)) {
			t.Fatalf("missing %q in result %.250s", marker, data)
		}
	}
	contains(call("list_mounts", nil), mount.ID)
	call("create_directory", args{"path": "docs"})
	write := asMap(call("write_file", args{"path": "docs/input.txt", "content": "first\n"}))
	call("apply_patch", args{"patch": "*** Begin Patch\n*** Update File: docs/input.txt\n@@\n-first\n+native-marker\n*** End Patch", "expected_sha256": write["sha256"]})
	contains(call("list_directory", args{"path": "docs"}), "input.txt")
	contains(call("stat_path", args{"path": "docs/input.txt"}), "input.txt")
	contains(call("read_file", args{"path": "docs/input.txt"}), "native-marker")
	contains(call("search_files", args{"path": "docs", "query": "native-marker"}), "input.txt")
	call("copy_path", args{"source": "docs/input.txt", "target": "docs/copy.txt"})
	call("move_path", args{"source": "docs/copy.txt", "target": "docs/moved.txt"})
	call("delete_path", args{"path": "docs/moved.txt"})
	if _, err := os.Stat(filepath.Join(mountDir, "docs", "moved.txt")); !os.IsNotExist(err) {
		t.Fatal("deleted file still exists", err)
	}
	for _, relative := range []string{"docs/input.txt", "docs%2Finput.txt"} {
		got, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "mcpc://mount/" + mount.ID + "/" + relative})
		if err != nil || len(got.Contents) != 1 || got.Contents[0].Text != "native-marker\n" {
			t.Fatalf("nested resource %s: %v", relative, err)
		}
	}
	if err := os.WriteFile(filepath.Join(mountDir, "large.txt"), bytes.Repeat([]byte("a"), 1<<20+1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "mcpc://mount/" + mount.ID + "/large.txt"}); err == nil || !strings.Contains(err.Error(), "RESOURCE_TOO_LARGE") {
		t.Fatalf("oversized resource: %v", err)
	}
	contains(call("run_command", args{"command": "echo native-shell"}), "native-shell")
	// Reuse this test executable as a portable HTTP fixture, launched by the
	// native shell just like a mounted development server.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	app := "fixture"
	command := "./fixture -test.run=^TestNativeLunaWebChild$"
	if runtime.GOOS == "windows" {
		app += ".exe"
		command = "fixture.exe -test.run=TestNativeLunaWebChild"
	}
	// Windows keeps every hard link to a running executable mapped, including
	// the test runner itself. Give the child its own removable executable.
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(mountDir, app), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatal(copyErr, closeErr)
	}
	proc := asMap(call("start_process", args{"command": command, "env": args{"MCPC_NATIVE_WEB_CHILD": "yes"}}))
	pid, ok := proc["id"].(string)
	if !ok || pid == "" {
		t.Fatal("missing managed process ID")
	}
	contains(call("list_processes", nil), pid)
	waitNative("child ready", func() bool {
		r := asMap(call("read_process_output", args{"process_id": pid}))
		v, _ := r["content"].(string)
		return strings.Contains(v, "native-ready")
	})
	contains(call("http_fetch", args{"process_id": pid, "path": "/?discount=20%25"}), "discount=20%25")
	tunnel := asMap(call("create_tunnel", args{"process_id": pid, "expires_in_seconds": 120}))
	id, ok := tunnel["tunnel_id"].(string)
	if !ok || id == "" {
		t.Fatal("missing tunnel ID")
	}
	contains(call("list_tunnels", nil), id)
	address, _ := tunnel["url"].(string)
	if !strings.HasPrefix(address, base+"/tunnel/") {
		t.Fatal("expected private fixture URL")
	}
	resp, err := httpServer.Client().Get(address)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || string(body) != "native-http " {
		t.Fatalf("tunnel status %d body %q: %v", resp.StatusCode, body, err)
	}
	call("close_tunnel", args{"tunnel_id": id})
	call("stop_process", args{"process_id": pid})
	port, ok := proc["port"].(float64)
	if !ok || port < 1 || port > 65535 {
		t.Fatalf("invalid child port: %v", proc["port"])
	}
	childAddress := fmt.Sprintf("127.0.0.1:%d", int(port))
	waitNative("child closed its listener", func() bool {
		// A fresh connection checks the listener itself without rebinding a
		// socket that might still be in TIME_WAIT on Windows.
		conn, err := net.DialTimeout("tcp4", childAddress, 3*time.Second)
		if err != nil {
			return !os.IsTimeout(err)
		}
		_ = conn.Close()
		return false
	})
	contains(call("list_computers", nil), mount.ID)
	status := asMap(call("computer_status", nil))
	// Exercise real approved capture/input where the native runner supplies
	// a desktop. Otherwise assert the explicit unavailable response.
	desktop := func(name string, a args, available bool) {
		t.Helper()
		if available {
			result := call(name, a)
			if name == "computer_screenshot" {
				for _, c := range result.Content {
					if frame, ok := c.(*mcp.ImageContent); ok {
						meta, _, err := image.DecodeConfig(bytes.NewReader(frame.Data))
						if err != nil || meta.Width != 8 || meta.Height != 8 {
							t.Fatalf("invalid 8x8 screenshot: %+v %v", meta, err)
						}
						return
					}
				}
				t.Fatal("native screenshot contained no image")
			}
			return
		}
		a["mount_id"] = mount.ID
		r, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: a})
		if err != nil || !r.IsError {
			t.Fatalf("%s missing unavailable response: %v", name, err)
		}
		detail, err := json.Marshal(r.Content)
		if err != nil || !bytes.Contains(detail, []byte("DESKTOP_UNAVAILABLE")) {
			t.Fatalf("%s returned an unexpected error: %.600s", name, detail)
		}
		covered[name] = true
		t.Logf("%s unavailable on this runner: %v", name, status["reason"])
	}
	capture, _ := status["capture_available"].(bool)
	input, _ := status["input_available"].(bool)
	if os.Getenv("MCPC_TEST_REQUIRE_DESKTOP") == "1" && (!capture || !input) {
		t.Fatalf("test desktop must support capture and input: %v", status)
	}
	desktop("computer_screenshot", args{"region": args{"x": 0, "y": 0, "width": 8, "height": 8}}, capture)
	desktop("computer_action", args{"action": "move", "x": 1, "y": 1}, input)
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if !covered[tool.Name] {
			t.Errorf("discovered tool %s was never exercised", tool.Name)
		}
	}
	t.Logf("%s/%s: %d registered tools exercised; native desktop capture=%t input=%t; same PID after authenticated reconnect", runtime.GOOS, runtime.GOARCH, len(covered), capture, input)
}

func TestNativeLunaWebChild(t *testing.T) {
	if os.Getenv("MCPC_NATIVE_WEB_CHILD") != "yes" {
		t.Skip("subprocess fixture")
	}
	fmt.Println("native-ready")
	err := http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "native-http %s", r.URL.RawQuery) }))
	t.Fatal(err)
}
