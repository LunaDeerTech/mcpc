//go:build linux

package computer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"image/color"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

func TestX11SessionDiagnostics(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_SESSION_TYPE", "")
	t.Setenv("DISPLAY", "")
	b := newBackend()
	status, err := b.Status(context.Background())
	if err != nil || status.CaptureAvailable || status.InputAvailable || !strings.Contains(status.Reason, "DISPLAY") {
		t.Fatalf("headless status = %+v, %v", status, err)
	}
	t.Setenv("XDG_SESSION_TYPE", "wayland")
	t.Setenv("DISPLAY", ":0")
	t.Setenv("MCPC_SWAY_OUTPUT", "")
	b = newBackend()
	status, err = b.Status(context.Background())
	if err != nil || status.Backend != "wayland-sway" || status.CaptureAvailable || status.InputAvailable || !strings.Contains(status.Reason, "Wayland") {
		t.Fatalf("Wayland status = %+v, %v", status, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = b.Screenshot(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled screenshot error = %v", err)
	}
}

func TestDecodeX11Pixels(t *testing.T) {
	for _, tc := range []struct {
		name             string
		bpp, order       byte
		data             []byte
		red, green, blue uint32
	}{
		{"32-bit little endian", 32, xproto.ImageOrderLSBFirst, []byte{0, 0, 255, 0, 0, 255, 0, 0}, 0xff0000, 0xff00, 0xff},
		{"24-bit padded", 24, xproto.ImageOrderLSBFirst, []byte{0, 0, 255, 0, 255, 0, 99, 99}, 0xff0000, 0xff00, 0xff},
		{"16-bit RGB565", 16, xproto.ImageOrderLSBFirst, []byte{0, 248, 224, 7}, 0xf800, 0x7e0, 0x1f},
		{"32-bit big endian", 32, xproto.ImageOrderMSBFirst, []byte{0, 255, 0, 0, 0, 0, 255, 0}, 0xff0000, 0xff00, 0xff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img, err := decodeX11Pixels(tc.data, 2, 1, xproto.Format{BitsPerPixel: tc.bpp, ScanlinePad: 32}, xproto.VisualInfo{RedMask: tc.red, GreenMask: tc.green, BlueMask: tc.blue}, tc.order)
			if err != nil {
				t.Fatal(err)
			}
			if got := img.RGBAAt(0, 0); got != (color.RGBA{255, 0, 0, 255}) {
				t.Fatalf("red = %v", got)
			}
			if got := img.RGBAAt(1, 0); got != (color.RGBA{0, 255, 0, 255}) {
				t.Fatalf("green = %v", got)
			}
		})
	}
	if _, err := decodeX11Pixels(nil, 2, 2, xproto.Format{BitsPerPixel: 32, ScanlinePad: 32}, xproto.VisualInfo{}, 0); err == nil {
		t.Fatal("accepted truncated screenshot")
	}
}

// This test starts its own server and never injects input into a user's desktop.
// Run it in CI with Xvfb installed; pure unit tests still run without Xvfb.
func TestX11DesktopIntegration(t *testing.T) {
	server, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb is not installed")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var logs bytes.Buffer
	cmd := exec.Command(server, "-displayfd", "3", "-screen", "0", "320x240x24", "-nolisten", "tcp", "-ac", "-noreset")
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	_ = r.SetReadDeadline(time.Now().Add(5 * time.Second))
	display, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		t.Fatalf("Xvfb start: %v: %s", err, logs.String())
	}
	t.Setenv("DISPLAY", ":"+strings.TrimSpace(display))
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	t.Setenv("XAUTHORITY", "/nonexistent-luna-test-xauthority")
	observer, err := xgb.NewConn()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(observer.Close)
	setup := xproto.Setup(observer)
	screen := setup.DefaultScreen(observer)
	b := newBackend()
	ctx := context.Background()
	status, err := b.Status(ctx)
	if err != nil || !status.InputAvailable || !status.CaptureAvailable || status.Width != 320 || status.Height != 240 {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if err := xproto.ChangeWindowAttributesChecked(observer, screen.Root, xproto.CwBackPixel, []uint32{0xff0000}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.ClearAreaChecked(observer, false, screen.Root, 0, 0, 0, 0).Check(); err != nil {
		t.Fatal(err)
	}
	img, err := b.Screenshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 320 || img.Bounds().Dy() != 240 || img.At(10, 10) != (color.RGBA{255, 0, 0, 255}) {
		t.Fatalf("screenshot bounds/pixel = %v / %v", img.Bounds(), img.At(10, 10))
	}
	win, err := xproto.NewWindowId(observer)
	if err != nil {
		t.Fatal(err)
	}
	events := uint32(xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease | xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease | xproto.EventMaskPointerMotion)
	if err := xproto.CreateWindowChecked(observer, screen.RootDepth, win, screen.Root, 0, 0, 320, 240, 0, xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwEventMask, []uint32{events}).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(observer, win).Check(); err != nil {
		t.Fatal(err)
	}
	if err := xproto.SetInputFocusChecked(observer, xproto.InputFocusPointerRoot, win, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	// Observe event keysyms while mappings are live, as desktop applications do.
	type observed struct {
		kind   byte
		key    xproto.Keysym
		button byte
		state  uint16
	}
	seen := make(chan observed, 256)
	go func() {
		for {
			event, err := observer.WaitForEvent()
			if err != nil || event == nil {
				return
			}
			switch event := event.(type) {
			case xproto.KeyPressEvent:
				mapping, err := xproto.GetKeyboardMapping(observer, event.Detail, 1).Reply()
				if err == nil && mapping != nil {
					column := 0
					if event.State&xproto.ModMaskShift != 0 && len(mapping.Keysyms) > 1 {
						column = 1
					}
					seen <- observed{kind: xproto.KeyPress, key: mapping.Keysyms[column], state: event.State}
				}
			case xproto.ButtonPressEvent:
				seen <- observed{kind: xproto.ButtonPress, button: byte(event.Detail)}
			}
		}
	}()
	xy := func(n int) *int { return &n }
	if err := b.Action(ctx, protocol.ComputerActionRequest{Action: "click", X: xy(42), Y: xy(57)}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-seen:
		if ev.kind != xproto.ButtonPress || ev.button != 1 {
			t.Fatalf("click event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("did not receive click")
	}
	ptr, err := xproto.QueryPointer(observer, screen.Root).Reply()
	if err != nil || ptr.RootX != 42 || ptr.RootY != 57 || ptr.Mask&xproto.ButtonMask1 != 0 {
		t.Fatalf("pointer after click = %+v, %v", ptr, err)
	}
	before, err := xproto.GetKeyboardMapping(observer, setup.MinKeycode, byte(int(setup.MaxKeycode)-int(setup.MinKeycode)+1)).Reply()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Action(ctx, protocol.ComputerActionRequest{Action: "type", Text: "Hi中文🙂\n"}); err != nil {
		t.Fatal(err)
	}
	for _, r := range "Hi中文🙂\n" {
		select {
		case ev := <-seen:
			if ev.kind != xproto.KeyPress || ev.key != x11RuneKeysym(r) {
				t.Fatalf("typed %q: event = %+v", r, ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("did not receive %q", r)
		}
	}
	after, err := xproto.GetKeyboardMapping(observer, setup.MinKeycode, byte(int(setup.MaxKeycode)-int(setup.MinKeycode)+1)).Reply()
	if err != nil || !reflect.DeepEqual(before.Keysyms, after.Keysyms) {
		t.Fatalf("keyboard map was not restored: %v", err)
	}
	t.Run("shifted keyboard layout", func(t *testing.T) {
		perKey := int(before.KeysymsPerKeycode)
		var offset int
		for offset = 0; offset < len(before.Keysyms); offset += perKey {
			if before.Keysyms[offset] == '1' {
				break
			}
		}
		if offset == len(before.Keysyms) {
			t.Fatal("Xvfb keyboard has no digit key")
		}
		key := xproto.Keycode(int(setup.MinKeycode) + offset/perKey)
		symbols := append([]xproto.Keysym(nil), before.Keysyms[offset:offset+perKey]...)
		for i := range symbols {
			if i%2 == 0 {
				symbols[i] = '&'
			} else {
				symbols[i] = '1'
			}
		}
		if err := xproto.ChangeKeyboardMappingChecked(observer, 1, key, before.KeysymsPerKeycode, symbols).Check(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := xproto.ChangeKeyboardMappingChecked(observer, 1, key, before.KeysymsPerKeycode, before.Keysyms[offset:offset+perKey]).Check(); err != nil {
				t.Error(err)
			}
		}()
		for _, tc := range []struct {
			keys    []string
			count   int
			control bool
		}{
			{[]string{"1", "ctrl"}, 3, true},
			{[]string{"1", "shift"}, 2, false},
			{[]string{"1"}, 2, false},
		} {
			if err := b.Action(ctx, protocol.ComputerActionRequest{Action: "key", Keys: tc.keys}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < tc.count; i++ {
				select {
				case ev := <-seen:
					if i == tc.count-1 && (ev.key != '1' || ev.state&xproto.ModMaskShift == 0 || (tc.control && ev.state&xproto.ModMaskControl == 0)) {
						t.Fatalf("shifted chord %v final event = %+v", tc.keys, ev)
					}
				case <-time.After(time.Second):
					t.Fatalf("missing event %d for chord %v", i, tc.keys)
				}
			}
		}
	})
	dragCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- b.Action(dragCtx, protocol.ComputerActionRequest{Action: "drag", X: xy(42), Y: xy(57), ToX: xy(200), ToY: xy(190)})
	}()
	select {
	case ev := <-seen:
		if ev.kind != xproto.ButtonPress {
			t.Fatalf("drag event = %+v", ev)
		}
		cancel()
	case <-time.After(time.Second):
		t.Fatal("drag did not press button")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled drag = %v", err)
	}
	ptr, err = xproto.QueryPointer(observer, screen.Root).Reply()
	if err != nil || ptr.Mask&xproto.ButtonMask1 != 0 {
		t.Fatalf("canceled drag left button held: %+v, %v", ptr, err)
	}
	// Cancel a long Unicode operation after its first press and check that both
	// keyboard state and all borrowed keycodes are restored.
	typeCtx, cancelType := context.WithCancel(ctx)
	defer cancelType()
	go func() {
		done <- b.Action(typeCtx, protocol.ComputerActionRequest{Action: "type", Text: strings.Repeat("中文", 100)})
	}()
	select {
	case <-seen:
		cancelType()
	case <-time.After(time.Second):
		t.Fatal("Unicode input did not begin")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled type = %v", err)
	}
	after, err = xproto.GetKeyboardMapping(observer, setup.MinKeycode, byte(int(setup.MaxKeycode)-int(setup.MinKeycode)+1)).Reply()
	if err != nil || !reflect.DeepEqual(before.Keysyms, after.Keysyms) {
		t.Fatalf("canceled type changed keyboard mapping: %v", err)
	}
	keymap, err := xproto.QueryKeymap(observer).Reply()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range keymap.Keys {
		if v != 0 {
			t.Fatal("canceled type left a key pressed")
		}
	}
	t.Run("mapping events do not block replies", func(t *testing.T) {
		floodCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		conn, closeConn, err := connectX11(floodCtx, os.Getenv("DISPLAY"))
		if err != nil {
			t.Fatal(err)
		}
		defer closeConn()
		// More events than xgb's queue capacity used to prevent its reader
		// from delivering replies or even processing a socket deadline.
		completed := make(chan error, 1)
		go func() {
			for i := 0; i < 5200; i++ {
				if err := xproto.ChangeKeyboardMappingChecked(conn, 1, setup.MinKeycode, before.KeysymsPerKeycode, before.Keysyms[:int(before.KeysymsPerKeycode)]).Check(); err != nil {
					completed <- err
					return
				}
			}
			_, err := xproto.GetInputFocus(conn).Reply()
			completed <- err
		}()
		select {
		case err := <-completed:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("MappingNotify flood blocked X11 replies")
		}
	})
}
