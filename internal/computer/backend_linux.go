//go:build linux

package computer

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"math/bits"
	"os"
	"strings"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

type x11Backend struct{ actions chan struct{} }

func newBackend() Backend {
	if strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") || os.Getenv("WAYLAND_DISPLAY") != "" {
		return swayBackend{}
	}
	return &x11Backend{actions: make(chan struct{}, 1)}
}

type x11Desktop struct {
	conn   *xgb.Conn
	close  func()
	setup  *xproto.SetupInfo
	screen *xproto.ScreenInfo
	rect   image.Rectangle
}

func openX11(ctx context.Context) (*x11Desktop, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") || os.Getenv("WAYLAND_DISPLAY") != "" {
		return nil, errors.New("Wayland is a separate desktop; restart Luna in the intended graphical session")
	}
	if os.Getenv("DISPLAY") == "" {
		return nil, errors.New("no X11 desktop session: start Luna as the logged-in desktop user with DISPLAY and XAUTHORITY available")
	}
	conn, closeConn, err := connectX11(ctx, os.Getenv("DISPLAY"))
	if err != nil {
		return nil, fmt.Errorf("connect to X11 desktop (check DISPLAY and XAUTHORITY): %w", err)
	}
	d := &x11Desktop{conn: conn, close: closeConn, setup: xproto.Setup(conn)}
	if conn.DefaultScreen >= len(d.setup.Roots) {
		closeConn()
		return nil, errors.New("the DISPLAY screen number does not exist on the X11 server")
	}
	d.screen = d.setup.DefaultScreen(conn)
	d.rect = image.Rect(0, 0, int(d.screen.WidthInPixels), int(d.screen.HeightInPixels))
	// RandR's primary output is a physical output; the root window can span
	// several monitors. Older X servers without RandR use their default screen.
	if err := initX11Extension(conn, "RANDR"); err == nil {
		version, err := randr.QueryVersion(conn, 1, 3).Reply()
		if err == nil && version != nil && (version.MajorVersion > 1 || version.MinorVersion >= 3) {
			resources, err := randr.GetScreenResourcesCurrent(conn, d.screen.Root).Reply()
			if err == nil && resources != nil {
				outputs := resources.Outputs
				if primary, err := randr.GetOutputPrimary(conn, d.screen.Root).Reply(); err == nil && primary != nil && primary.Output != 0 {
					outputs = append([]randr.Output{primary.Output}, outputs...)
				}
				for _, output := range outputs {
					info, err := randr.GetOutputInfo(conn, output, resources.ConfigTimestamp).Reply()
					if err != nil || info == nil || info.Crtc == 0 || info.Connection != randr.ConnectionConnected {
						continue
					}
					crtc, err := randr.GetCrtcInfo(conn, info.Crtc, resources.ConfigTimestamp).Reply()
					if err == nil && crtc != nil && crtc.Width > 0 && crtc.Height > 0 {
						d.rect = image.Rect(int(crtc.X), int(crtc.Y), int(crtc.X)+int(crtc.Width), int(crtc.Y)+int(crtc.Height))
						break
					}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

func (b *x11Backend) Status(ctx context.Context) (protocol.ComputerStatus, error) {
	status := protocol.ComputerStatus{Platform: "linux", Backend: "x11"}
	d, err := openX11(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		status.Reason = err.Error()
		return status, nil
	}
	defer d.close()
	status.Width, status.Height = d.rect.Dx(), d.rect.Dy()
	var reasons []string
	probe, err := xproto.GetImage(d.conn, xproto.ImageFormatZPixmap, xproto.Drawable(d.screen.Root), int16(d.rect.Min.X), int16(d.rect.Min.Y), 1, 1, ^uint32(0)).Reply()
	if err == nil && probe != nil {
		_, err = d.decodeImage(probe, 1, 1)
	}
	status.CaptureAvailable = err == nil && probe != nil
	if !status.CaptureAvailable {
		reasons = append(reasons, fmt.Sprintf("X11 screen capture unavailable: %v", err))
	}
	if err := initX11Extension(d.conn, "XTEST"); err != nil {
		reasons = append(reasons, "XTEST extension unavailable; enable XTEST on the X11 server for mouse and keyboard control")
	} else {
		status.InputAvailable = true
	}
	status.Reason = strings.Join(reasons, "; ")
	return status, ctx.Err()
}

func (b *x11Backend) Screenshot(ctx context.Context) (image.Image, error) {
	d, err := openX11(ctx)
	if err != nil {
		return nil, err
	}
	defer d.close()
	w, h := d.rect.Dx(), d.rect.Dy()
	if err := validDimensions(w, h); err != nil {
		return nil, err
	}
	reply, err := xproto.GetImage(d.conn, xproto.ImageFormatZPixmap, xproto.Drawable(d.screen.Root), int16(d.rect.Min.X), int16(d.rect.Min.Y), uint16(w), uint16(h), ^uint32(0)).Reply()
	if err != nil {
		return nil, fmt.Errorf("capture X11 display: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return d.decodeImage(reply, w, h)
}

func (d *x11Desktop) decodeImage(reply *xproto.GetImageReply, width, height int) (*image.RGBA, error) {
	if reply == nil {
		return nil, errors.New("X11 connection closed during screen capture")
	}
	var format xproto.Format
	for _, f := range d.setup.PixmapFormats {
		if f.Depth == reply.Depth {
			format = f
			break
		}
	}
	var visual xproto.VisualInfo
	for _, depth := range d.screen.AllowedDepths {
		for _, v := range depth.Visuals {
			if v.VisualId == reply.Visual {
				visual = v
			}
		}
	}
	if visual.Class != xproto.VisualClassTrueColor || visual.RedMask == 0 || visual.GreenMask == 0 || visual.BlueMask == 0 {
		return nil, errors.New("X11 capture requires a TrueColor display")
	}
	return decodeX11Pixels(reply.Data, width, height, format, visual, d.setup.ImageByteOrder)
}

func decodeX11Pixels(data []byte, width, height int, format xproto.Format, visual xproto.VisualInfo, byteOrder byte) (*image.RGBA, error) {
	bpp, pad := int(format.BitsPerPixel), int(format.ScanlinePad)
	if (bpp != 16 && bpp != 24 && bpp != 32) || pad == 0 || pad%8 != 0 || width <= 0 || height <= 0 {
		return nil, errors.New("unsupported X11 pixel format")
	}
	stride := ((width*bpp + pad - 1) / pad) * (pad / 8)
	if len(data) < stride*height {
		return nil, errors.New("truncated X11 screenshot")
	}
	component := func(pixel, mask uint32) uint8 {
		if mask == 0 {
			return 0
		}
		shift := bits.TrailingZeros32(mask)
		return uint8(uint64((pixel&mask)>>shift) * 255 / uint64(mask>>shift))
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	// The usual 24-bit TrueColor desktop is delivered as packed BGRX. Copy its
	// channels directly instead of scaling three bit masks for every pixel.
	if bpp == 32 && byteOrder == xproto.ImageOrderLSBFirst && visual.RedMask == 0xff0000 && visual.GreenMask == 0xff00 && visual.BlueMask == 0xff {
		for y := range height {
			src, dst := data[y*stride:y*stride+4*width], out.Pix[y*out.Stride:(y+1)*out.Stride]
			for i := 0; i < len(src); i += 4 {
				dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i+2], src[i+1], src[i], 255
			}
		}
		return out, nil
	}
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			i := y*stride + x*bpp/8
			var pixel uint32
			for j := 0; j < bpp/8; j++ {
				if byteOrder == xproto.ImageOrderLSBFirst {
					pixel |= uint32(data[i+j]) << (8 * j)
				} else {
					pixel = (pixel << 8) | uint32(data[i+j])
				}
			}
			out.SetRGBA(x, y, color.RGBA{component(pixel, visual.RedMask), component(pixel, visual.GreenMask), component(pixel, visual.BlueMask), 255})
		}
	}
	return out, nil
}

// x11Input tracks only the keys/buttons pressed by this action. Releasing them
// does not depend on the request context, so cancellation cannot leave a drag
// or modifier held down.
type x11Input struct {
	d       *x11Desktop
	keys    []byte
	buttons []byte
}

func (in *x11Input) send(kind, detail byte, x, y int) error {
	return xtest.FakeInputChecked(in.d.conn, kind, detail, 0, in.d.screen.Root, int16(x), int16(y), 0).Check()
}

func (in *x11Input) release() error {
	var errs []error
	for i := len(in.keys) - 1; i >= 0; i-- {
		errs = append(errs, in.send(xproto.KeyRelease, in.keys[i], 0, 0))
	}
	for i := len(in.buttons) - 1; i >= 0; i-- {
		errs = append(errs, in.send(xproto.ButtonRelease, in.buttons[i], 0, 0))
	}
	in.keys, in.buttons = nil, nil
	return errors.Join(errs...)
}

func (in *x11Input) keyPress(key byte) error {
	in.keys = append(in.keys, key)
	return in.send(xproto.KeyPress, key, 0, 0)
}

func (in *x11Input) buttonPress(button byte) error {
	in.buttons = append(in.buttons, button)
	return in.send(xproto.ButtonPress, button, 0, 0)
}

func x11Pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (b *x11Backend) Action(ctx context.Context, req protocol.ComputerActionRequest) (err error) {
	select {
	case b.actions <- struct{}{}:
		defer func() { <-b.actions }()
	case <-ctx.Done():
		return ctx.Err()
	}
	d, err := openX11(ctx)
	if err != nil {
		return err
	}
	defer d.close()
	if err := initX11Extension(d.conn, "XTEST"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("XTEST extension unavailable; enable XTEST on the X11 server")
	}
	in := &x11Input{d: d}
	defer func() { err = errors.Join(err, in.release()) }()
	move := func(x, y *int) error {
		if x == nil || y == nil || *x < 0 || *y < 0 || *x >= d.rect.Dx() || *y >= d.rect.Dy() {
			return errors.New("mouse coordinates are outside the primary display")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rootX, rootY := *x+d.rect.Min.X, *y+d.rect.Min.Y
		if rootX < 0 || rootY < 0 || rootX > 32767 || rootY > 32767 {
			return errors.New("X11 pointer coordinates exceed the supported desktop range")
		}
		return in.send(xproto.MotionNotify, 0, rootX, rootY)
	}
	button := byte(1)
	switch req.Button {
	case "", "left":
	case "middle":
		button = 2
	case "right":
		button = 3
	default:
		return errors.New("unsupported mouse button")
	}
	click := func(button byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := in.buttonPress(button); err != nil {
			return err
		}
		return in.release()
	}
	switch req.Action {
	case "move":
		return move(req.X, req.Y)
	case "click", "double_click":
		if err := move(req.X, req.Y); err != nil {
			return err
		}
		if err := click(button); err != nil {
			return err
		}
		if req.Action == "double_click" {
			if err := x11Pause(ctx, 70*time.Millisecond); err != nil {
				return err
			}
			return click(button)
		}
		return nil
	case "drag":
		if err := move(req.X, req.Y); err != nil {
			return err
		}
		if req.ToX == nil || req.ToY == nil {
			return errors.New("drag requires destination coordinates")
		}
		if err := in.buttonPress(button); err != nil {
			return err
		}
		for step := 1; step <= 20; step++ {
			if err := x11Pause(ctx, 10*time.Millisecond); err != nil {
				return err
			}
			x, y := *req.X+(*req.ToX-*req.X)*step/20, *req.Y+(*req.ToY-*req.Y)*step/20
			if err := move(&x, &y); err != nil {
				return err
			}
		}
		return nil
	case "scroll":
		if err := move(req.X, req.Y); err != nil {
			return err
		}
		for _, axis := range []struct {
			ticks              int
			negative, positive byte
		}{{req.DeltaY, 4, 5}, {req.DeltaX, 6, 7}} {
			button, ticks := axis.positive, axis.ticks
			if ticks < 0 {
				button, ticks = axis.negative, -ticks
			}
			for i := 0; i < ticks; i++ {
				if err := click(button); err != nil {
					return err
				}
			}
		}
		return nil
	case "key":
		return in.chord(ctx, req.Keys)
	case "type":
		return in.typeText(ctx, req.Text)
	default:
		return errors.New("unsupported computer action")
	}
}

func x11Keysym(name string) xproto.Keysym {
	name = strings.ToLower(name)
	if len(name) == 1 && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= '0' && name[0] <= '9')) {
		return xproto.Keysym(name[0])
	}
	if len(name) >= 2 && name[0] == 'f' {
		for i := 1; i <= 12; i++ {
			if name == fmt.Sprintf("f%d", i) {
				return xproto.Keysym(0xffbd + i)
			}
		}
	}
	return map[string]xproto.Keysym{
		"ctrl": 0xffe3, "alt": 0xffe9, "shift": 0xffe1, "meta": 0xffeb,
		"enter": 0xff0d, "tab": 0xff09, "escape": 0xff1b, "backspace": 0xff08,
		"delete": 0xffff, "space": 0x20, "left": 0xff51, "up": 0xff52,
		"right": 0xff53, "down": 0xff54, "home": 0xff50, "end": 0xff57,
		"pageup": 0xff55, "pagedown": 0xff56,
	}[name]
}

func (in *x11Input) keyboardMapping() (*xproto.GetKeyboardMappingReply, error) {
	setup := in.d.setup
	mapping, err := xproto.GetKeyboardMapping(in.d.conn, setup.MinKeycode, byte(int(setup.MaxKeycode)-int(setup.MinKeycode)+1)).Reply()
	if err == nil && (mapping == nil || mapping.KeysymsPerKeycode == 0) {
		err = errors.New("X11 keyboard mapping unavailable")
	}
	return mapping, err
}

func (in *x11Input) chord(ctx context.Context, names []string) error {
	mapping, err := in.keyboardMapping()
	if err != nil {
		return err
	}
	lookup := func(symbol xproto.Keysym) (byte, bool) {
		for column := 0; column < 2 && column < int(mapping.KeysymsPerKeycode); column++ {
			for i := column; i < len(mapping.Keysyms); i += int(mapping.KeysymsPerKeycode) {
				if mapping.Keysyms[i] == symbol {
					return byte(int(in.d.setup.MinKeycode) + i/int(mapping.KeysymsPerKeycode)), column == 1
				}
			}
		}
		return 0, false
	}
	modifierNames := []string{"ctrl", "alt", "shift", "meta"}
	modifiers := map[string]bool{}
	var regular []byte
	for _, name := range names {
		name = strings.ToLower(name)
		symbol := x11Keysym(name)
		if symbol == 0 {
			return fmt.Errorf("unsupported key %q", name)
		}
		key, shifted := lookup(symbol)
		if key == 0 {
			return fmt.Errorf("key %q is unavailable in the current X11 keyboard layout", name)
		}
		isModifier := false
		for _, modifier := range modifierNames {
			if name == modifier {
				modifiers[name], isModifier = true, true
			}
		}
		if !isModifier {
			regular = append(regular, key)
			if shifted {
				modifiers["shift"] = true
			}
		}
	}
	// Layouts such as AZERTY put digits in the shifted slot. Resolve that
	// slot with an implicit Shift and press all modifiers before regular keys,
	// regardless of their order in the requested chord.
	var keys []byte
	for _, name := range modifierNames {
		if modifiers[name] {
			key, _ := lookup(x11Keysym(name))
			if key == 0 {
				return fmt.Errorf("modifier %q is unavailable in the current X11 keyboard layout", name)
			}
			keys = append(keys, key)
		}
	}
	keys = append(keys, regular...)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := in.keyPress(key); err != nil {
			return err
		}
	}
	return nil
}

func x11RuneKeysym(r rune) xproto.Keysym {
	switch r {
	case '\n', '\r':
		return 0xff0d
	case '\t':
		return 0xff09
	}
	if r <= 0xff {
		return xproto.Keysym(r)
	}
	return xproto.Keysym(0x01000000 | uint32(r))
}

func (in *x11Input) typeText(ctx context.Context, text string) (err error) {
	mapping, err := in.keyboardMapping()
	if err != nil {
		return err
	}
	// Never overwrite an in-use keyboard binding. Empty keycodes are borrowed
	// in batches, with every original mapping restored even on cancellation.
	perKey := int(mapping.KeysymsPerKeycode)
	var free []byte
	for i := 0; i < len(mapping.Keysyms); i += perKey {
		empty := true
		for _, symbol := range mapping.Keysyms[i : i+perKey] {
			empty = empty && symbol == 0
		}
		if empty {
			free = append(free, byte(int(in.d.setup.MinKeycode)+i/perKey))
		}
	}
	if len(free) == 0 {
		return errors.New("Unicode input requires an unused X11 keycode; no free keyboard mapping is available")
	}
	changed := make(map[byte]bool)
	defer func() {
		err = errors.Join(err, in.release())
		for key := range changed {
			i := (int(key) - int(in.d.setup.MinKeycode)) * perKey
			restoreErr := xproto.ChangeKeyboardMappingChecked(in.d.conn, 1, xproto.Keycode(key), mapping.KeysymsPerKeycode, mapping.Keysyms[i:i+perKey]).Check()
			err = errors.Join(err, restoreErr)
		}
	}()
	runes := []rune(text)
	for len(runes) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		assigned := make(map[rune]byte)
		end := 0
		for end < len(runes) {
			r := runes[end]
			if _, ok := assigned[r]; !ok {
				if len(assigned) == len(free) {
					break
				}
				key := free[len(assigned)]
				symbols := make([]xproto.Keysym, perKey)
				for i := range symbols {
					symbols[i] = x11RuneKeysym(r)
				}
				changed[key] = true
				if err := xproto.ChangeKeyboardMappingChecked(in.d.conn, 1, xproto.Keycode(key), mapping.KeysymsPerKeycode, symbols).Check(); err != nil {
					return fmt.Errorf("set temporary Unicode keyboard mapping: %w", err)
				}
				assigned[r] = key
			}
			end++
		}
		// MappingNotify precedes the key events. Give desktop clients time to
		// refresh their XKB caches before injecting the first key in each batch.
		if err := x11Pause(ctx, 20*time.Millisecond); err != nil {
			return err
		}
		for _, r := range runes[:end] {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := in.keyPress(assigned[r]); err != nil {
				return err
			}
			if err := in.release(); err != nil {
				return err
			}
			if err := x11Pause(ctx, time.Millisecond); err != nil {
				return err
			}
		}
		// Keep this batch mapped while consumers process the queued key events.
		if err := x11Pause(ctx, 20*time.Millisecond); err != nil {
			return err
		}
		runes = runes[end:]
	}
	return nil
}
