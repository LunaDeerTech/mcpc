//go:build linux

package terra

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lunaclient "github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// Run the public MCP endpoint, real Luna reverse connection and real desktop
// backend together. Always start a private Xvfb; never use the user's DISPLAY.
func TestComputerMCPRealLunaXvfb(t *testing.T) {
	xvfb, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	readDisplay, writeDisplay, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readDisplay.Close()
	log, err := os.Create(filepath.Join(t.TempDir(), "xvfb.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.CommandContext(ctx, xvfb, "-displayfd", "3", "-screen", "0", "320x240x24", "-nolisten", "tcp", "-ac", "-noreset")
	cmd.ExtraFiles = []*os.File{writeDisplay}
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		writeDisplay.Close()
		t.Fatal(err)
	}
	writeDisplay.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	_ = readDisplay.SetReadDeadline(time.Now().Add(3 * time.Second))
	display, err := bufio.NewReader(readDisplay).ReadString('\n')
	if err != nil {
		t.Fatalf("Xvfb startup failed: %v", err)
	}
	t.Setenv("DISPLAY", ":"+strings.TrimSpace(display))
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	t.Setenv("XAUTHORITY", filepath.Join(t.TempDir(), "unused-xauthority"))

	observer, err := xgb.NewConn()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(observer.Close)
	screen := xproto.Setup(observer).DefaultScreen(observer)
	window, err := xproto.NewWindowId(observer)
	if err != nil {
		t.Fatal(err)
	}
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskButtonPress)
	if err := xproto.CreateWindowChecked(observer, screen.RootDepth, window, screen.Root, 0, 0, 320, 240, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwBackPixel|xproto.CwEventMask, []uint32{0xff0000, mask}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(observer, window).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.SetInputFocusChecked(observer, xproto.InputFocusPointerRoot, window, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	type observedInput struct {
		key    xproto.Keysym
		button byte
		err    error
	}
	events := make(chan observedInput, 8)
	observerDone := make(chan struct{})
	go func() {
		defer close(observerDone)
		for {
			event, err := observer.WaitForEvent()
			if err != nil || event == nil {
				return
			}
			switch event := event.(type) {
			case xproto.ButtonPressEvent:
				events <- observedInput{button: byte(event.Detail)}
			case xproto.KeyPressEvent:
				mapping, err := xproto.GetKeyboardMapping(observer, event.Detail, 1).Reply()
				if err != nil || mapping == nil || len(mapping.Keysyms) == 0 {
					events <- observedInput{err: err}
					return
				}
				// This tiny desktop application changes its visible content on input,
				// allowing a later MCP screenshot to verify an actual GUI state change.
				if err := xproto.ChangeWindowAttributesChecked(observer, window, xproto.CwBackPixel, []uint32{0x00ff00}).Check(); err != nil {
					events <- observedInput{err: err}
					return
				}
				if err := xproto.ClearAreaChecked(observer, false, window, 0, 0, 0, 0).Check(); err != nil {
					events <- observedInput{err: err}
					return
				}
				events <- observedInput{key: mapping.Keysyms[0]}
			}
		}
	}()
	t.Cleanup(func() {
		observer.Close()
		select {
		case <-observerDone:
		case <-time.After(time.Second):
			t.Error("X11 observer did not stop")
		}
	})

	server, project, mount, publicURL, private := newComputerTestServer(t)
	luna := &lunaclient.Client{
		ConfigPath: filepath.Join(t.TempDir(), "luna.json"), Version: "computer-integration-test",
		Config: lunaclient.Config{LunaID: mount.LunaID, Name: "Computer Luna", TerraURL: publicURL, PrivateKey: base64.RawURLEncoding.EncodeToString(private)},
	}
	lunaCtx, stopLuna := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- luna.Run(lunaCtx) }()
	t.Cleanup(func() {
		stopLuna()
		select {
		case err := <-runDone:
			if err != nil {
				t.Errorf("Luna stopped with error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("real Luna did not stop")
		}
	})
	deadline := time.Now().Add(3 * time.Second)
	for !server.broker.HasCapability(mount.LunaID, "computer_use") && time.Now().Before(deadline) {
		select {
		case err := <-runDone:
			t.Fatalf("real Luna exited before connecting: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if !server.broker.HasCapability(mount.LunaID, "computer_use") {
		t.Fatal("real Luna did not advertise computer_use")
	}
	token, _, err := server.auth.IssueMCPTokenContext(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token, TokenType: "Bearer"}))
	httpClient.Timeout = 3 * time.Second
	t.Cleanup(httpClient.CloseIdleConnections)
	client := mcp.NewClient(&mcp.Implementation{Name: "real-computer-test", Version: "test"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: publicURL + "/mcp/" + project.ID, HTTPClient: httpClient, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	status := callComputerTestTool(t, session, "computer_status", map[string]any{"mount_id": mount.ID}, "")
	statusJSON, _ := json.Marshal(status.StructuredContent)
	var availability struct {
		Capture bool `json:"capture_available"`
		Input   bool `json:"input_available"`
		Width   int  `json:"width"`
		Height  int  `json:"height"`
	}
	if err := json.Unmarshal(statusJSON, &availability); err != nil || !availability.Capture || !availability.Input || availability.Width != 320 || availability.Height != 240 {
		t.Fatalf("real desktop status: %s (%v)", statusJSON, err)
	}
	screenshot := func(want color.RGBA) {
		t.Helper()
		result := callComputerTestTool(t, session, "computer_screenshot", map[string]any{"mount_id": mount.ID}, "")
		for _, content := range result.Content {
			if content, ok := content.(*mcp.ImageContent); ok {
				img, _, err := image.Decode(bytes.NewReader(content.Data))
				if err != nil {
					t.Fatal(err)
				}
				if img.Bounds().Dx() != 320 || img.Bounds().Dy() != 240 || color.RGBAModel.Convert(img.At(10, 10)) != want {
					t.Fatalf("desktop screenshot bounds/pixel: %v / %v, wanted %v", img.Bounds(), img.At(10, 10), want)
				}
				return
			}
		}
		t.Fatal("real desktop screenshot did not return MCP image")
	}
	screenshot(color.RGBA{R: 255, A: 255})
	callComputerTestTool(t, session, "computer_action", map[string]any{"mount_id": mount.ID, "action": "click", "x": 42, "y": 57}, "")
	select {
	case event := <-events:
		if event.err != nil || event.button != 1 {
			t.Fatalf("real mouse event: %#v", event)
		}
	case <-ctx.Done():
		t.Fatal("desktop application did not receive click")
	}
	pointer, err := xproto.QueryPointer(observer, screen.Root).Reply()
	if err != nil || pointer.RootX != 42 || pointer.RootY != 57 || pointer.Mask&xproto.ButtonMask1 != 0 {
		t.Fatalf("desktop mouse coordinates/release: %#v (%v)", pointer, err)
	}
	callComputerTestTool(t, session, "computer_action", map[string]any{"mount_id": mount.ID, "action": "type", "text": "你"}, "")
	select {
	case event := <-events:
		if event.err != nil || event.key != xproto.Keysym(0x01000000|uint32('你')) {
			t.Fatalf("real Unicode event: %#v", event)
		}
	case <-ctx.Done():
		t.Fatal("desktop application did not receive Unicode input")
	}
	screenshot(color.RGBA{G: 255, A: 255})
}
