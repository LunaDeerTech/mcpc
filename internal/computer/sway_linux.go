//go:build linux

package computer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"golang.org/x/sys/unix"
)

// Sway uses one operator-selected output for screenshots and pointer coordinates.
// Keyboard input follows the desktop seat’s current focus.
type swayBackend struct{}

type swayOutput struct {
	Name, Transform string
	Active          bool
	Power           *bool
	Rect            struct{ X, Y, Width, Height int }
	Mode            struct{ Width, Height int } `json:"current_mode"`
}

func (o swayOutput) bounds() image.Rectangle {
	return image.Rect(o.Rect.X, o.Rect.Y, o.Rect.X+o.Rect.Width, o.Rect.Y+o.Rect.Height)
}

type swayDisplay struct {
	name          string
	width, height int             // oriented physical pixels
	rect          image.Rectangle // logical coordinates relative to the layout origin
	scale         float64
}

func swayOutputGeometry(outputs []swayOutput, name string) (swayDisplay, error) {
	var selected *swayOutput
	var layout image.Rectangle
	for i := range outputs {
		o := &outputs[i]
		if !o.Active {
			continue
		}
		layout = layout.Union(o.bounds())
		if o.Name == name {
			selected = o
		}
	}
	if selected == nil || selected.Power != nil && !*selected.Power {
		return swayDisplay{}, errors.New("selected Sway output is inactive; check MCPC_SWAY_OUTPUT against swaymsg -t get_outputs")
	}
	o := selected
	w, h := o.Mode.Width, o.Mode.Height
	switch o.Transform {
	case "90", "270", "flipped-90", "flipped-270":
		w, h = h, w
	case "normal", "180", "flipped", "flipped-180":
	default:
		return swayDisplay{}, errors.New("unknown Sway output transform")
	}
	if err := validDimensions(w, h); err != nil {
		return swayDisplay{}, err
	}
	if o.Rect.Width <= 0 || o.Rect.Height <= 0 ||
		int64(w)*int64(o.Rect.Height) != int64(h)*int64(o.Rect.Width) {
		return swayDisplay{}, errors.New("Sway output scale does not map its logical bounds to native screenshot pixels; select an exact output scale")
	}
	r := o.bounds()
	for _, other := range outputs {
		if other.Active && other.Name != name && other.bounds().Overlaps(r) {
			return swayDisplay{}, errors.New("selected Sway output overlaps another active output; choose a non-overlapping layout")
		}
	}
	r = r.Sub(layout.Min)
	return swayDisplay{name, w, h, r, float64(w) / float64(o.Rect.Width)}, nil
}

// Both utilities must operate on the same logged-in compositor. WAYLAND_SOCKET
// (an inherited FD) cannot be forwarded to independently launched helpers.
func swayPeer(ctx context.Context, path string) (int32, error) {
	if !filepath.IsAbs(path) {
		return 0, errors.New("expected absolute Sway socket path")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var getErr error
	if err := raw.Control(func(fd uintptr) { cred, getErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, err
	}
	if getErr != nil {
		return 0, getErr
	}
	if cred.Uid != uint32(os.Geteuid()) {
		return 0, errors.New("Sway desktop belongs to another user")
	}
	return cred.Pid, nil
}

func swaySession(ctx context.Context) (swayDisplay, error) {
	if err := ctx.Err(); err != nil {
		return swayDisplay{}, err
	}
	name := os.Getenv("MCPC_SWAY_OUTPUT")
	display := os.Getenv("WAYLAND_DISPLAY")
	ipc := os.Getenv("SWAYSOCK")
	if name == "" || display == "" || ipc == "" || os.Getenv("WAYLAND_SOCKET") != "" {
		return swayDisplay{}, errors.New("Wayland requires a Sway desktop with MCPC_SWAY_OUTPUT, SWAYSOCK and WAYLAND_DISPLAY from that session; other desktops can use an X11 login")
	}
	if !filepath.IsAbs(display) {
		display = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), display)
	}
	compositor, err := swayPeer(ctx, display)
	if err != nil {
		return swayDisplay{}, err
	}
	peer, err := swayPeer(ctx, ipc)
	if err != nil {
		return swayDisplay{}, err
	}
	if peer != compositor {
		return swayDisplay{}, errors.New("SWAYSOCK and WAYLAND_DISPLAY refer to different compositors")
	}
	if id := os.Getenv("XDG_SESSION_ID"); id != "" {
		data, err := exec.CommandContext(ctx, "loginctl", "show-session", "-p", "LockedHint", "-p", "Active", "--", id).Output()
		lines := "\n" + string(data) + "\n"
		if err != nil || !strings.Contains(lines, "\nLockedHint=no\n") || !strings.Contains(lines, "\nActive=yes\n") {
			return swayDisplay{}, errors.New("Sway login session is locked, inactive, or could not be verified by loginctl")
		}
	}
	var outputs []swayOutput
	if err := swayQuery(ctx, "get_outputs", &outputs); err != nil {
		return swayDisplay{}, err
	}
	return swayOutputGeometry(outputs, name)
}

func swayQuery(ctx context.Context, query string, value any) error {
	b, err := exec.CommandContext(ctx, "swaymsg", "-r", "-t", query).Output()
	if err != nil {
		return fmt.Errorf("swaymsg %s: %w", query, err)
	}
	return json.Unmarshal(b, value)
}

type swayReply struct {
	Success bool
	Error   string
}

func swayCommand(ctx context.Context, cmd string) error {
	data, err := exec.CommandContext(ctx, "swaymsg", "-r", "seat seat0 cursor "+cmd).Output()
	var replies []swayReply
	if json.Unmarshal(data, &replies) == nil && len(replies) == 1 && !replies[0].Success {
		return errors.New(replies[0].Error)
	}
	if err != nil {
		return err
	}
	if len(replies) != 1 || !replies[0].Success {
		return errors.New("unexpected Sway cursor command reply")
	}
	return nil
}

func (swayBackend) Status(ctx context.Context) (protocol.ComputerStatus, error) {
	s := protocol.ComputerStatus{Platform: "linux", Backend: "wayland-sway"}
	d, err := swaySession(ctx)
	if err != nil {
		s.Reason = err.Error()
		return s, ctx.Err()
	}
	s.Width, s.Height = d.width, d.height
	// Inspect the compositor's advertised protocols without creating input
	// devices, capturing pixels or warping the user's pointer.
	protos, err := exec.CommandContext(ctx, "wayland-info", "-i", "zw").Output()
	if err != nil {
		s.Reason = "install wayland-info and run Luna in the Sway desktop session"
		return s, ctx.Err()
	}
	has := func(name string) bool { return bytes.Contains(protos, []byte(name)) }
	var reasons []string
	_, grimErr := exec.LookPath("grim")
	s.CaptureAvailable = grimErr == nil && has("zwlr_screencopy_manager_v1")
	if !s.CaptureAvailable {
		reasons = append(reasons, "capture requires grim and Sway's screencopy protocol")
	}
	var seats []struct {
		Name         string
		Capabilities int
	}
	seatErr := swayQuery(ctx, "get_seats", &seats)
	_, typeErr := exec.LookPath("wtype")
	_, pointerErr := exec.LookPath("wlrctl")
	switch {
	case seatErr != nil || len(seats) != 1 || seats[0].Name != "seat0" || seats[0].Capabilities&1 == 0:
		reasons = append(reasons, "input requires a single Sway seat0 with a pointer")
	case pointerErr != nil || !has("zwlr_virtual_pointer_manager_v1"):
		reasons = append(reasons, "input requires wlrctl and Sway's virtual-pointer protocol")
	case typeErr != nil || !has("zwp_virtual_keyboard_manager_v1"):
		reasons = append(reasons, "input requires wtype and Sway's virtual-keyboard protocol")
	default:
		// An unknown verb has no side effects. Supported Sway versions return
		// the actual cursor grammar; generic unknown-command errors do not match.
		probe := swayCommand(ctx, "__mcpc_probe button1")
		if probe != nil && strings.Contains(probe.Error(), "cursor <set>") && strings.Contains(probe.Error(), "press|release") {
			s.InputAvailable = true
		} else {
			reasons = append(reasons, "this Sway version does not expose the seat cursor commands")
		}
	}
	s.Reason = strings.Join(reasons, "; ")
	return s, ctx.Err()
}

func (swayBackend) Screenshot(ctx context.Context) (image.Image, error) {
	d, err := swaySession(ctx)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "grim", "-o", d.name, "-s", strconv.FormatFloat(d.scale, 'f', -1, 64), "-t", "png", "-l", "1", "-")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	r := bufio.NewReader(out)
	header, err := r.Peek(33)
	if err != nil {
		return nil, fmt.Errorf("grim did not return a PNG from the selected output: %w", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(header))
	if err != nil || cfg.Width != d.width || cfg.Height != d.height {
		return nil, errors.New("Sway output dimensions changed; capture again after the display settles")
	}
	img, err := png.Decode(r)
	if err != nil {
		return nil, err
	}
	if err := cmd.Wait(); err != nil {
		return nil, err
	}
	return img, nil
}

func (d swayDisplay) cursor(x, y int) string {
	// Zero means “leave this axis unchanged” to older Sway versions. Aim at
	// the pixel centre in the logical output layout, including its offset.
	px := float64(d.rect.Min.X) + (float64(x)+0.5)/d.scale
	py := float64(d.rect.Min.Y) + (float64(y)+0.5)/d.scale
	return fmt.Sprintf("set %.6f %.6f", px, py)
}

func (swayBackend) Action(ctx context.Context, a protocol.ComputerActionRequest) (err error) {
	d, err := swaySession(ctx)
	if err != nil {
		return err
	}
	if err := ValidateAction(&a, d.width, d.height); err != nil {
		return err
	}
	if a.Action == "type" {
		cmd := exec.CommandContext(ctx, "wtype", "-s", "100", "-")
		cmd.Stdin = strings.NewReader(a.Text)
		cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")
		return cmd.Run()
	}
	if a.Action == "key" {
		tool, args := swayChord(a.Keys)
		return exec.CommandContext(ctx, tool, args...).Run()
	}
	if err := swayCommand(ctx, d.cursor(*a.X, *a.Y)); err != nil {
		return err
	}
	if a.Action == "move" {
		return nil
	}
	if a.Action == "scroll" {
		// The Sway IPC scroll command can succeed without delivering an axis
		// event. wlrctl sends continuous Wayland scroll units (10 per notch).
		return exec.CommandContext(ctx, "wlrctl", "pointer", "scroll", strconv.Itoa(a.DeltaY*10), strconv.Itoa(a.DeltaX*10)).Run()
	}
	btn := map[string]string{"left": "button1", "middle": "button2", "right": "button3"}[a.Button]
	held := false
	release := func() error {
		clean, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		e := swayCommand(clean, "release "+btn)
		held = e != nil
		return e
	}
	defer func() {
		if held {
			err = errors.Join(err, release())
		}
	}()
	n := 1
	if a.Action == "double_click" {
		n = 2
	}
	for i := 0; i < n; i++ {
		if i > 0 {
			if err := x11Pause(ctx, 70*time.Millisecond); err != nil {
				return err
			}
		}
		held = true // request could reach Sway even if its response is interrupted
		if err := swayCommand(ctx, "press "+btn); err != nil {
			return err
		}
		if a.Action == "drag" {
			// During a button grab, Sway's absolute warp changes the internal
			// position without delivering pointer motion to the client. Use
			// the compositor's virtual pointer for the actual drag events.
			// Released wlrctl versions round motion arguments to whole logical
			// pixels. Take the difference between cumulative positions so
			// small moves are not repeatedly rounded away on scaled displays.
			logicalDelta := func(from, to int) float64 {
				return math.Floor((float64(to)+0.5)/d.scale) - math.Floor((float64(from)+0.5)/d.scale)
			}
			dx, dy := logicalDelta(*a.X, *a.ToX), logicalDelta(*a.Y, *a.ToY)
			prevX, prevY := 0, 0
			for step := 1; step <= 12; step++ {
				if err := x11Pause(ctx, 10*time.Millisecond); err != nil {
					return err
				}
				x, y := int(math.Round(dx*float64(step)/12)), int(math.Round(dy*float64(step)/12))
				if x != prevX || y != prevY {
					if err := exec.CommandContext(ctx, "wlrctl", "pointer", "move", strconv.Itoa(x-prevX), strconv.Itoa(y-prevY)).Run(); err != nil {
						return err
					}
				}
				prevX, prevY = x, y
			}
		}
		if err := release(); err != nil {
			return err
		}
	}
	return nil
}

func swayChord(keys []string) (string, []string) {
	// wlrctl's stable ASCII keymap also delivers accelerator bindings to
	// clients such as GTK, which can ignore shortcuts on wtype's dynamic map.
	// ValidateAction has already grouped modifiers before all ordinary keys.
	last := keys[len(keys)-1]
	if ascii, ok := map[string]string{"space": " ", "tab": "\t", "enter": "\n", "escape": "\x1b", "backspace": "\b"}[last]; ok {
		last = ascii
	}
	if len(last) == 1 {
		var mods []string
		for _, key := range keys[:len(keys)-1] {
			switch key {
			case "ctrl", "shift", "alt":
				mods = append(mods, strings.ToUpper(key))
			case "meta":
				mods = append(mods, "SUPER")
			}
		}
		if len(mods) == len(keys)-1 {
			args := []string{"keyboard", "type", last}
			if len(mods) > 0 {
				args = append(args, "modifiers", strings.Join(mods, ","))
			}
			return "wlrctl", args
		}
	}

	aliases := map[string]string{"enter": "Return", "pageup": "Prior", "pagedown": "Next", "meta": "logo"}
	var press, release []string
	for _, key := range keys {
		name := key
		if v := aliases[key]; v != "" {
			name = v
		}
		down, up := "-P", "-p"
		if key == "shift" || key == "ctrl" || key == "alt" || key == "meta" {
			down, up = "-M", "-m"
		}
		press = append(press, down, name)
		release = append([]string{up, name}, release...)
	}
	// Some GTK clients miss the final entry in wtype's temporary keymap
	// when resolving editing shortcuts. Reserve that slot for XKB's
	// VoidSymbol. Releasing this never-pressed symbol types no character.
	args := append([]string{"-s", "100"}, press...)
	args = append(args, release...)
	return "wtype", append(args, "-p", "VoidSymbol")
}
