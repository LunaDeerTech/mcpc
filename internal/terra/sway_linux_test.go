//go:build linux

package terra

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// scripts/test-sway.sh supplies a private compositor, seat and test window.
func TestComputerMCPRealLunaSway(t *testing.T) {
	events := os.Getenv("MCPC_TEST_SWAY_EVENTS")
	if events == "" {
		t.Skip("run scripts/test-sway.sh to create an isolated desktop")
	}
	dir := filepath.Dir(events)
	if dir != os.Getenv("XDG_RUNTIME_DIR") || os.Getenv("SWAYSOCK") != filepath.Join(dir, "sway.sock") || os.Getenv("MCPC_SWAY_OUTPUT") != "X11-1" {
		t.Fatal("expected the private Sway test environment")
	}
	session, mountID := startDesktopMCP(t, t.Context())
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		args["mount_id"] = mountID
		return callComputerTestTool(t, session, name, args, "")
	}
	raw, err := json.Marshal(call("computer_status", map[string]any{}).StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var status protocol.ComputerStatus
	if err := json.Unmarshal(raw, &status); err != nil || status.Backend != "wayland-sway" || !status.InputAvailable || !status.CaptureAvailable || status.Width != 960 || status.Height != 600 {
		t.Fatalf("unexpected desktop status: %s (%v)", raw, err)
	}
	verifyPixel := func(want color.RGBA) {
		t.Helper()
		for _, content := range call("computer_screenshot", map[string]any{}).Content {
			if shot, ok := content.(*mcp.ImageContent); ok {
				img, _, err := image.Decode(bytes.NewReader(shot.Data))
				if err != nil {
					t.Fatal(err)
				}
				if img.Bounds().Size() != image.Pt(960, 600) || color.RGBAModel.Convert(img.At(100, 100)) != want {
					t.Fatalf("desktop bounds %v, pixel %v, want %v", img.Bounds(), img.At(100, 100), want)
				}
				return
			}
		}
		t.Fatal("missing screenshot")
	}
	verifyPixel(color.RGBA{R: 210, G: 18, B: 25, A: 255})
	for _, action := range []map[string]any{
		{"action": "move", "x": 240, "y": 101},
		{"action": "click", "x": 135, "y": 85},
		{"action": "double_click", "x": 195, "y": 150, "button": "right"},
		{"action": "drag", "x": 140, "y": 222, "to_x": 355, "to_y": 295},
		{"action": "scroll", "x": 235, "y": 221, "delta_y": 2},
		{"action": "type", "text": "早安世界"},
		{"action": "key", "keys": []string{"ctrl", "a"}},
		{"action": "type", "text": "验证成功"},
		{"action": "key", "keys": []string{"left"}},
		{"action": "type", "text": "间"},
		{"action": "key", "keys": []string{"home"}},
		{"action": "type", "text": "首"},
	} {
		call("computer_action", action)
	}

	// Delivery is asynchronous. Check events seen by GTK rather than accepting
	// an acknowledgement from the compositor or the input tool as evidence.
	want := []string{"move 240 101", "down 135 85", "up 135 85", "up 195 150", "up 195 150", "down 140 222", "up 355 295", "scroll 235 221", "text 早安世界", "text 验证成功", "text 验证成间功", "text 首验证成间功"}
	for deadline := time.Now().Add(3 * time.Second); ; {
		data, err := os.ReadFile(events)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(data), "\n")
		var missing string
		for _, event := range want {
			i := slices.Index(lines, event)
			if i < 0 {
				missing = event
				break
			}
			lines = lines[i+1:]
		}
		if missing == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("desktop did not observe %q in sequence:\n%s", missing, data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	verifyPixel(color.RGBA{R: 33, G: 172, B: 83, A: 255})
}
