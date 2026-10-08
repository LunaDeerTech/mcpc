//go:build windows

package computer

import (
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"golang.org/x/sys/windows"
)

var (
	winUser32                   = windows.NewLazySystemDLL("user32.dll")
	winGDI32                    = windows.NewLazySystemDLL("gdi32.dll")
	winWTS32                    = windows.NewLazySystemDLL("wtsapi32.dll")
	winWTSQuerySession          = winWTS32.NewProc("WTSQuerySessionInformationW")
	winOpenInputDesktop         = winUser32.NewProc("OpenInputDesktop")
	winCloseDesktop             = winUser32.NewProc("CloseDesktop")
	winGetThreadDesktop         = winUser32.NewProc("GetThreadDesktop")
	winGetUserObjectInformation = winUser32.NewProc("GetUserObjectInformationW")
	winSetThreadDPI             = winUser32.NewProc("SetThreadDpiAwarenessContext")
	winGetSystemMetrics         = winUser32.NewProc("GetSystemMetrics")
	winGetDC                    = winUser32.NewProc("GetDC")
	winReleaseDC                = winUser32.NewProc("ReleaseDC")
	winCreateCompatibleDC       = winGDI32.NewProc("CreateCompatibleDC")
	winDeleteDC                 = winGDI32.NewProc("DeleteDC")
	winCreateDIBSection         = winGDI32.NewProc("CreateDIBSection")
	winDeleteObject             = winGDI32.NewProc("DeleteObject")
	winSelectObject             = winGDI32.NewProc("SelectObject")
	winBitBlt                   = winGDI32.NewProc("BitBlt")
	winGDIFlush                 = winGDI32.NewProc("GdiFlush")
	winSetPhysicalCursorPos     = winUser32.NewProc("SetPhysicalCursorPos")
	winSendInput                = winUser32.NewProc("SendInput")
	winGetForegroundWindow      = winUser32.NewProc("GetForegroundWindow")
	winGetWindowThreadProcessID = winUser32.NewProc("GetWindowThreadProcessId")
	winGetKeyboardLayout        = winUser32.NewProc("GetKeyboardLayout")
	winVkKeyScan                = winUser32.NewProc("VkKeyScanExW")
	winMapVirtualKey            = winUser32.NewProc("MapVirtualKeyExW")
)

const (
	winKeyUp       = 0x0002
	winKeyUnicode  = 0x0004
	winKeyScanCode = 0x0008
	winKeyExtended = 0x0001
)

type windowsBackend struct{}

func newBackend() Backend { return &windowsBackend{} }

// Keep Win32's thread-local DPI and desktop state on one OS thread. Changing
// the process-wide DPI mode would interfere with other components in Luna.
func winDesktopThread(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runtime.LockOSThread()
	cleanup := func() { runtime.UnlockOSThread() }
	if err := winSetThreadDPI.Find(); err != nil {
		cleanup()
		return nil, fmt.Errorf("physical-pixel desktop operations require Windows 10 version 1607 or later: %w", err)
	}
	previous, _, callErr := winSetThreadDPI.Call(^uintptr(3)) // PER_MONITOR_AWARE_V2 (-4).
	if previous == 0 {
		previous, _, callErr = winSetThreadDPI.Call(^uintptr(2)) // PER_MONITOR_AWARE (-3).
	}
	if previous == 0 {
		cleanup()
		return nil, winFailure("set per-monitor DPI awareness", callErr)
	}
	return func() { winSetThreadDPI.Call(previous); runtime.UnlockOSThread() }, nil
}

func winFailure(operation string, err error) error {
	if err == nil || errors.Is(err, syscall.Errno(0)) {
		return fmt.Errorf("Windows %s failed", operation)
	}
	return fmt.Errorf("Windows %s: %w", operation, err)
}

func winDesktopName(desktop uintptr) (string, error) {
	var name [256]uint16
	var needed uint32
	ok, _, err := winGetUserObjectInformation.Call(desktop, 2, uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Sizeof(name)), uintptr(unsafe.Pointer(&needed)))
	if ok == 0 {
		return "", winFailure("read desktop name", err)
	}
	return windows.UTF16ToString(name[:]), nil
}

// A service in session 0, a locked workstation, and a UAC secure desktop must
// not advertise input capability. Do not switch desktops or dismiss prompts.
func winDesktopSize() (int, int, error) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return 0, 0, fmt.Errorf("identify Windows desktop session: %w", err)
	}
	if session == 0 {
		return 0, 0, errors.New("Windows services cannot access the user desktop; run Luna in a signed-in, unlocked user session")
	}
	var state *uint32
	var stateBytes uint32
	ok, _, callErr := winWTSQuerySession.Call(0, uintptr(session), 8, uintptr(unsafe.Pointer(&state)), uintptr(unsafe.Pointer(&stateBytes))) // WTSConnectState.
	if ok == 0 {
		return 0, 0, winFailure("query desktop session", callErr)
	}
	if state == nil {
		return 0, 0, errors.New("Windows desktop session state is unavailable")
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(state)))
	if stateBytes < 4 || *state != 0 { // WTSActive.
		return 0, 0, errors.New("Windows desktop session is disconnected or inactive; sign in or reconnect the remote desktop session")
	}
	desktop, _, err := winOpenInputDesktop.Call(0, 0, 0x0001) // DESKTOP_READOBJECTS.
	if desktop == 0 {
		return 0, 0, fmt.Errorf("no accessible interactive desktop; run Luna in a signed-in, unlocked user session: %w", winFailure("open input desktop", err))
	}
	defer winCloseDesktop.Call(desktop)
	inputName, err := winDesktopName(desktop)
	if err != nil {
		return 0, 0, err
	}
	currentDesktop, _, callErr := winGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	if currentDesktop == 0 {
		return 0, 0, winFailure("get thread desktop", callErr)
	}
	currentName, err := winDesktopName(currentDesktop)
	if err != nil {
		return 0, 0, err
	}
	if !strings.EqualFold(inputName, "Default") || !strings.EqualFold(inputName, currentName) {
		return 0, 0, errors.New("desktop is locked, showing a secure prompt, or belongs to another session; unlock Windows and run Luna on the default user desktop")
	}
	width, _, _ := winGetSystemMetrics.Call(0) // SM_CXSCREEN; per-monitor DPI aware.
	height, _, _ := winGetSystemMetrics.Call(1)
	// Bound allocations as well as the signed Win32 dimensions. These bounds
	// permit large displays while refusing malformed/headless display metrics.
	if width == 0 || height == 0 || width > 32768 || height > 32768 || width*height > 100_000_000 {
		return 0, 0, errors.New("Windows primary display is unavailable or exceeds the supported 100 megapixel capture size")
	}
	return int(width), int(height), nil
}

func (b *windowsBackend) Status(ctx context.Context) (protocol.ComputerStatus, error) {
	status := protocol.ComputerStatus{Platform: "windows", Backend: "win32"}
	done, err := winDesktopThread(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		status.Reason = err.Error()
		return status, nil
	}
	defer done()
	status.Width, status.Height, err = winDesktopSize()
	if err != nil {
		status.Reason = err.Error()
		return status, nil
	}
	status.CaptureAvailable, status.InputAvailable = true, true
	status.Reason = "Input can control applications running at Luna's privilege level; Windows blocks input into elevated applications and secure prompts."
	return status, nil
}

type winBitmapInfo struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
	Colors        [1]uint32
}

func (b *windowsBackend) Screenshot(ctx context.Context) (image.Image, error) {
	done, err := winDesktopThread(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	width, height, err := winDesktopSize()
	if err != nil {
		return nil, err
	}
	dc, _, callErr := winGetDC.Call(0)
	if dc == 0 {
		return nil, winFailure("get screen device context", callErr)
	}
	defer winReleaseDC.Call(0, dc)
	memoryDC, _, callErr := winCreateCompatibleDC.Call(dc)
	if memoryDC == 0 {
		return nil, winFailure("create capture device context", callErr)
	}
	defer winDeleteDC.Call(memoryDC)
	info := winBitmapInfo{Size: 40, Width: int32(width), Height: -int32(height), Planes: 1, BitCount: 32}
	var pixels unsafe.Pointer
	bitmap, _, callErr := winCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&info)), 0, uintptr(unsafe.Pointer(&pixels)), 0, 0)
	if bitmap == 0 {
		return nil, winFailure("create capture bitmap", callErr)
	}
	defer winDeleteObject.Call(bitmap)
	if pixels == nil {
		return nil, errors.New("Windows capture bitmap has no pixel buffer")
	}
	previous, _, callErr := winSelectObject.Call(memoryDC, bitmap)
	if previous == 0 || previous == ^uintptr(0) {
		return nil, winFailure("select capture bitmap", callErr)
	}
	defer winSelectObject.Call(memoryDC, previous)
	ok, _, callErr := winBitBlt.Call(memoryDC, 0, 0, uintptr(width), uintptr(height), dc, 0, 0, 0x40CC0020) // SRCCOPY | CAPTUREBLT.
	if ok == 0 {
		return nil, winFailure("capture primary display", callErr)
	}
	ok, _, callErr = winGDIFlush.Call()
	if ok == 0 {
		return nil, winFailure("flush screen capture", callErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output := image.NewRGBA(image.Rect(0, 0, width, height))
	bgra := unsafe.Slice((*byte)(pixels), width*height*4)
	for offset := 0; offset < len(bgra); offset += 4 {
		output.Pix[offset], output.Pix[offset+1], output.Pix[offset+2], output.Pix[offset+3] = bgra[offset+2], bgra[offset+1], bgra[offset], 255
	}
	return output, ctx.Err()
}

// Go's natural pointer alignment matches the Win32 INPUT union on both ARM64
// and AMD64 (and 32-bit Windows). KEYBDINPUT occupies the same union storage.
type winMouseInput struct {
	DX        int32
	DY        int32
	MouseData uint32
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

type winKeyboardInput struct {
	VK        uint16
	Scan      uint16
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

type winInput struct {
	Type uint32
	Data winMouseInput
}

func winKeyboardEvent(key winKeyboardInput) winInput {
	input := winInput{Type: 1}
	*(*winKeyboardInput)(unsafe.Pointer(&input.Data)) = key
	return input
}

func winInject(input winInput) error {
	inserted, _, err := winSendInput.Call(1, uintptr(unsafe.Pointer(&input)), unsafe.Sizeof(input))
	runtime.KeepAlive(input)
	if inserted != 1 {
		return fmt.Errorf("input injection was blocked; unlock the desktop and ensure the target application is not elevated: %w", winFailure("SendInput", err))
	}
	return nil
}

func winMove(x, y int) error {
	ok, _, err := winSetPhysicalCursorPos.Call(uintptr(x), uintptr(y))
	if ok == 0 {
		return winFailure("move cursor", err)
	}
	return nil
}

func winButtonFlags(button string) (uint32, uint32, error) {
	switch button {
	case "", "left":
		return 0x0002, 0x0004, nil
	case "right":
		return 0x0008, 0x0010, nil
	case "middle":
		return 0x0020, 0x0040, nil
	default:
		return 0, 0, fmt.Errorf("unsupported mouse button %q", button)
	}
}

func winMouseEvent(flags, data uint32) error {
	return winInject(winInput{Data: winMouseInput{Flags: flags, MouseData: data}})
}

func winPause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func winClick(ctx context.Context, down, up uint32) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = winMouseEvent(down, 0); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, winMouseEvent(up, 0)) }()
	return nil
}

func (b *windowsBackend) Action(ctx context.Context, request protocol.ComputerActionRequest) error {
	switch request.Action {
	case "move", "click", "double_click", "drag", "scroll", "key", "type":
	default:
		return fmt.Errorf("unsupported computer action %q", request.Action)
	}
	done, err := winDesktopThread(ctx)
	if err != nil {
		return err
	}
	defer done()
	width, height, err := winDesktopSize()
	if err != nil {
		return err
	}
	if request.Action == "key" {
		return winChord(ctx, request.Keys)
	}
	if request.Action == "type" {
		return winType(ctx, request.Text)
	}
	if request.X == nil || request.Y == nil || *request.X < 0 || *request.Y < 0 || *request.X >= width || *request.Y >= height {
		return errors.New("mouse coordinates are outside the primary display")
	}
	if request.Action == "drag" && (request.ToX == nil || request.ToY == nil || *request.ToX < 0 || *request.ToY < 0 || *request.ToX >= width || *request.ToY >= height) {
		return errors.New("drag destination is outside the primary display")
	}
	down, up, err := winButtonFlags(request.Button)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := winMove(*request.X, *request.Y); err != nil {
		return err
	}
	switch request.Action {
	case "move":
		return nil
	case "click":
		return winClick(ctx, down, up)
	case "double_click":
		if err := winClick(ctx, down, up); err != nil {
			return err
		}
		if err := winPause(ctx, 50*time.Millisecond); err != nil {
			return err
		}
		return winClick(ctx, down, up)
	case "drag":
		return winDrag(ctx, *request.X, *request.Y, *request.ToX, *request.ToY, down, up)
	case "scroll":
		if request.DeltaX > 1000 || request.DeltaX < -1000 || request.DeltaY > 1000 || request.DeltaY < -1000 {
			return errors.New("scroll delta exceeds 1000 ticks")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if request.DeltaX != 0 {
			if err := winMouseEvent(0x1000, uint32(int32(request.DeltaX*120))); err != nil {
				return err
			}
		}
		if request.DeltaY != 0 {
			return winMouseEvent(0x0800, uint32(int32(-request.DeltaY*120)))
		}
		return nil
	default:
		return fmt.Errorf("unsupported computer action %q", request.Action)
	}
}

func winDrag(ctx context.Context, x, y, toX, toY int, down, up uint32) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = winMouseEvent(down, 0); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, winMouseEvent(up, 0)) }()
	for step := 1; step <= 20; step++ {
		if err := winPause(ctx, 10*time.Millisecond); err != nil {
			return err
		}
		if err := winMove(x+(toX-x)*step/20, y+(toY-y)*step/20); err != nil {
			return err
		}
	}
	return nil
}

var winNamedKeys = map[string]uint16{
	"ctrl": 0x11, "alt": 0x12, "shift": 0x10, "meta": 0x5B,
	"enter": 0x0D, "tab": 0x09, "escape": 0x1B, "backspace": 0x08,
	"delete": 0x2E, "space": 0x20, "left": 0x25, "right": 0x27,
	"up": 0x26, "down": 0x28, "home": 0x24, "end": 0x23,
	"pageup": 0x21, "pagedown": 0x22,
	"f1": 0x70, "f2": 0x71, "f3": 0x72, "f4": 0x73,
	"f5": 0x74, "f6": 0x75, "f7": 0x76, "f8": 0x77,
	"f9": 0x78, "f10": 0x79, "f11": 0x7A, "f12": 0x7B,
}

func winActiveLayout() uintptr {
	foreground, _, _ := winGetForegroundWindow.Call()
	thread, _, _ := winGetWindowThreadProcessID.Call(foreground, 0)
	layout, _, _ := winGetKeyboardLayout.Call(thread)
	return layout
}

func winScanKey(vk uint16, layout uintptr) winKeyboardInput {
	scan, _, _ := winMapVirtualKey.Call(uintptr(vk), 4, layout) // MAPVK_VK_TO_VSC_EX.
	if scan == 0 {
		return winKeyboardInput{VK: vk}
	}
	flags := uint32(winKeyScanCode)
	if scan&0xFF00 == 0xE000 {
		flags |= winKeyExtended
	}
	return winKeyboardInput{Scan: uint16(scan & 0xFF), Flags: flags}
}

// Resolve the entire chord before pressing anything. VkKeyScanEx translates
// letters/digits using the foreground application's layout, including Shift
// for digits on layouts such as French AZERTY.
func winChordKeys(keys []string, layout uintptr) ([]winKeyboardInput, error) {
	var modifiers, regular []uint16
	seen := map[uint16]bool{}
	appendKey := func(vk uint16) {
		if seen[vk] {
			return
		}
		seen[vk] = true
		if vk == 0x10 || vk == 0x11 || vk == 0x12 || vk == 0x5B {
			modifiers = append(modifiers, vk)
		} else {
			regular = append(regular, vk)
		}
	}
	for _, key := range keys {
		key = strings.ToLower(key)
		if vk, ok := winNamedKeys[key]; ok {
			appendKey(vk)
			continue
		}
		if len(key) != 1 || !((key[0] >= 'a' && key[0] <= 'z') || (key[0] >= '0' && key[0] <= '9')) {
			return nil, fmt.Errorf("unsupported key %q", key)
		}
		mapping, _, _ := winVkKeyScan.Call(uintptr(key[0]), layout)
		if uint16(mapping) == 0xFFFF {
			return nil, fmt.Errorf("key %q is unavailable in the active Windows keyboard layout", key)
		}
		if mapping&0x0100 != 0 {
			appendKey(0x10)
		}
		if mapping&0x0200 != 0 {
			appendKey(0x11)
		}
		if mapping&0x0400 != 0 {
			appendKey(0x12)
		}
		appendKey(uint16(mapping & 0xFF))
	}
	result := make([]winKeyboardInput, 0, len(modifiers)+len(regular))
	for _, vk := range append(modifiers, regular...) {
		result = append(result, winScanKey(vk, layout))
	}
	return result, nil
}

func winChord(ctx context.Context, keys []string) (err error) {
	resolved, err := winChordKeys(keys, winActiveLayout())
	if err != nil {
		return err
	}
	return winPressKeys(ctx, resolved, winInject)
}

func winPressKeys(ctx context.Context, resolved []winKeyboardInput, inject func(winInput) error) (err error) {
	pressed := make([]winKeyboardInput, 0, len(resolved))
	defer func() {
		for i := len(pressed) - 1; i >= 0; i-- {
			release := pressed[i]
			release.Flags |= winKeyUp
			err = errors.Join(err, inject(winKeyboardEvent(release)))
		}
	}()
	for _, key := range resolved {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := inject(winKeyboardEvent(key)); err != nil {
			return err
		}
		pressed = append(pressed, key)
	}
	return ctx.Err()
}

func winType(ctx context.Context, text string) error {
	layout := winActiveLayout()
	for _, character := range strings.ReplaceAll(text, "\r\n", "\n") {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Finish a UTF-16 surrogate pair before honoring cancellation, so
		// cancellation cannot leave a half-written supplementary character.
		for _, key := range winRuneKeys(character, layout) {
			if err := winInject(winKeyboardEvent(key)); err != nil {
				return err
			}
			key.Flags |= winKeyUp
			if err := winInject(winKeyboardEvent(key)); err != nil {
				// A failed release is retried once even if the caller canceled.
				return errors.Join(err, winInject(winKeyboardEvent(key)))
			}
		}
	}
	return ctx.Err()
}

func winRuneKeys(character rune, layout uintptr) []winKeyboardInput {
	if character == '\r' || character == '\n' {
		return []winKeyboardInput{winScanKey(0x0D, layout)}
	}
	if character == '\t' {
		return []winKeyboardInput{winScanKey(0x09, layout)}
	}
	units := utf16.Encode([]rune{character})
	keys := make([]winKeyboardInput, len(units))
	for i, unit := range units {
		keys[i] = winKeyboardInput{Scan: unit, Flags: winKeyUnicode}
	}
	return keys
}
