package computer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

var (
	ErrInvalidArgument = errors.New("invalid computer action")
	ErrUnavailable     = errors.New("desktop unavailable")
)

// Controller serializes access to the device, including screenshots. Waiting
// requests respect cancellation and never inject input after their deadline.
type Controller struct {
	backend Backend
	gate    chan struct{}
}

func New() *Controller { return NewWithBackend(NewBackend()) }

func NewWithBackend(backend Backend) *Controller {
	return &Controller{backend: backend, gate: make(chan struct{}, 1)}
}

func (c *Controller) Handle(ctx context.Context, operation string, request protocol.ComputerRequest) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request.Region != nil && operation != protocol.ComputerScreenshotRegion {
		return nil, fmt.Errorf("%w: region is only valid for a cropped screenshot", ErrInvalidArgument)
	}
	status, err := c.backend.Status(ctx)
	if err != nil {
		return nil, err
	}
	if status.Platform == "" {
		status.Platform = runtime.GOOS
	}
	switch operation {
	case "computer_status":
		return status, nil
	case "computer_screenshot", protocol.ComputerScreenshotRegion:
		region := request.Region
		if region == nil && operation == protocol.ComputerScreenshotRegion {
			return nil, fmt.Errorf("%w: missing screenshot region", ErrInvalidArgument)
		}
		shot, err := c.capture(ctx, status, region)
		if err != nil {
			return nil, err
		}
		return *shot, nil
	case "computer_action", protocol.ComputerActionObserve:
		action := request.ComputerActionRequest
		if !status.InputAvailable {
			return nil, fmt.Errorf("%w: %s", ErrUnavailable, status.Reason)
		}
		if operation == protocol.ComputerActionObserve && !status.CaptureAvailable {
			return nil, fmt.Errorf("%w: cannot observe the desktop after input: %s", ErrUnavailable, status.Reason)
		}
		if err := ValidateAction(&action, status.Width, status.Height); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := c.backend.Action(ctx, action); err != nil {
			return nil, err
		}
		result := protocol.ComputerActionResult{Action: action.Action, Completed: true}
		if operation == protocol.ComputerActionObserve {
			// Let the application paint its initial response. The gate stays held
			// until capture finishes, so another MCP request cannot interleave.
			select {
			case <-ctx.Done():
				result.ScreenshotError = ctx.Err().Error()
			case <-time.After(100 * time.Millisecond):
				shot, err := c.capture(ctx, status, nil)
				if err != nil {
					result.ScreenshotError = err.Error()
				} else {
					result.Screenshot = shot
				}
			}
		} else if err := ctx.Err(); err != nil {
			return nil, err
		}
		return result, nil
	default:
		return nil, fmt.Errorf("%w: unknown operation", ErrInvalidArgument)
	}
}

func (c *Controller) capture(ctx context.Context, status protocol.ComputerStatus, region *protocol.ComputerRegion) (*protocol.ComputerScreenshot, error) {
	if !status.CaptureAvailable {
		return nil, fmt.Errorf("%w: %s", ErrUnavailable, status.Reason)
	}
	if err := validDimensions(status.Width, status.Height); err != nil {
		return nil, err
	}
	if region != nil && !regionFits(region, status.Width, status.Height) {
		return nil, fmt.Errorf("%w: region must fit entirely within the primary display", ErrInvalidArgument)
	}
	img, err := c.backend.Screenshot(ctx)
	if err != nil {
		return nil, err
	}
	if img == nil {
		return nil, errors.New("desktop backend returned no screenshot")
	}
	bounds := img.Bounds()
	if err := validDimensions(bounds.Dx(), bounds.Dy()); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var origin image.Point
	if region != nil {
		if bounds.Dx() != status.Width || bounds.Dy() != status.Height {
			return nil, fmt.Errorf("%w: display size changed during capture; check computer_status", ErrUnavailable)
		}
		origin = image.Pt(region.X, region.Y)
		start := bounds.Min.Add(origin)
		rect := image.Rectangle{Min: start, Max: start.Add(image.Pt(region.Width, region.Height))}
		if sub, ok := img.(interface {
			SubImage(image.Rectangle) image.Image
		}); ok {
			img = sub.SubImage(rect)
		} else {
			crop := image.NewRGBA(image.Rect(0, 0, region.Width, region.Height))
			draw.Draw(crop, crop.Bounds(), img, start, draw.Src)
			img = crop
		}
	}
	bounds = img.Bounds()
	buf := &limitedImageBuffer{ctx: ctx}
	mime := "image/png"
	if err := png.Encode(buf, img); err != nil {
		if !errors.Is(err, errImageTooLarge) {
			return nil, err
		}
		mime = "image/jpeg"
		encoded := false
		for _, quality := range []int{85, 65, 45} {
			buf = &limitedImageBuffer{ctx: ctx}
			if err := jpeg.Encode(buf, img, &jpeg.Options{Quality: quality}); err == nil {
				encoded = true
				break
			} else if !errors.Is(err, errImageTooLarge) {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if !encoded {
			return nil, errImageTooLarge
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &protocol.ComputerScreenshot{
		MIMEType: mime, Data: buf.data.Bytes(), Width: bounds.Dx(), Height: bounds.Dy(),
		CoordinateSpace: "primary_display_pixels", OriginX: origin.X, OriginY: origin.Y,
	}, nil
}

func validDimensions(width, height int) error {
	if width <= 0 || height <= 0 || width > 16384 || height > 16384 || int64(width)*int64(height) > 64<<20 {
		return fmt.Errorf("%w: invalid or unsupported primary display size", ErrUnavailable)
	}
	return nil
}

var errImageTooLarge = errors.New("screenshot exceeds 4 MiB encoded image limit")

// Subtract instead of adding user-supplied coordinates, which may overflow.
func regionFits(r *protocol.ComputerRegion, width, height int) bool {
	return r.Width > 0 && r.Height > 0 && r.X >= 0 && r.Y >= 0 && r.X <= width-r.Width && r.Y <= height-r.Height
}

type limitedImageBuffer struct {
	data bytes.Buffer
	ctx  context.Context
}

func (b *limitedImageBuffer) Write(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) > protocol.MaxComputerImageBytes-b.data.Len() {
		return 0, errImageTooLarge
	}
	return b.data.Write(p)
}

// ValidateAction rejects irrelevant fields too, preventing accidental input when
// an agent supplies a misspelled action or mixes keyboard and pointer arguments.
func ValidateAction(a *protocol.ComputerActionRequest, width, height int) error {
	invalid := func(message string) error { return fmt.Errorf("%w: %s", ErrInvalidArgument, message) }
	mouse := false
	switch a.Action {
	case "move", "click", "double_click", "drag", "scroll":
		mouse = true
	case "key", "type":
	default:
		return invalid("action must be move, click, double_click, drag, scroll, key, or type")
	}
	if mouse {
		if a.X == nil || a.Y == nil {
			return invalid("x and y are required for mouse actions")
		}
		if err := validDimensions(width, height); err != nil {
			return err
		}
		if *a.X < 0 || *a.Y < 0 || *a.X >= width || *a.Y >= height {
			return invalid("coordinates are outside the primary display")
		}
	} else if a.X != nil || a.Y != nil {
		return invalid("keyboard actions do not accept x or y")
	}
	if a.Action == "drag" {
		if a.ToX == nil || a.ToY == nil {
			return invalid("to_x and to_y are required for drag")
		}
		if *a.ToX < 0 || *a.ToY < 0 || *a.ToX >= width || *a.ToY >= height {
			return invalid("drag destination is outside the primary display")
		}
	} else if a.ToX != nil || a.ToY != nil {
		return invalid("to_x and to_y are only valid for drag")
	}
	if a.Action == "click" || a.Action == "double_click" || a.Action == "drag" {
		if a.Button == "" {
			a.Button = "left"
		}
		if a.Button != "left" && a.Button != "right" && a.Button != "middle" {
			return invalid("button must be left, right, or middle")
		}
	} else if a.Button != "" {
		return invalid("button is only valid for clicking or dragging")
	}
	if a.Action == "scroll" {
		if a.DeltaX < -100 || a.DeltaX > 100 || a.DeltaY < -100 || a.DeltaY > 100 || (a.DeltaX == 0 && a.DeltaY == 0) {
			return invalid("scroll requires nonzero delta_x or delta_y, each between -100 and 100")
		}
	} else if a.DeltaX != 0 || a.DeltaY != 0 {
		return invalid("scroll deltas are only valid for scroll")
	}
	if a.Action == "type" {
		if a.Text == "" || len(a.Text) > 16384 || !utf8.ValidString(a.Text) || strings.ContainsRune(a.Text, 0) {
			return invalid("text must contain 1 to 16384 UTF-8 bytes without NUL")
		}
	} else if a.Text != "" {
		return invalid("text is only valid for type")
	}
	if a.Action == "key" {
		if len(a.Keys) == 0 || len(a.Keys) > 8 {
			return invalid("key requires 1 to 8 keys")
		}
		seen := map[string]bool{}
		keys := make([]string, len(a.Keys))
		for i, name := range a.Keys {
			key := canonicalKey(name)
			if key == "" || seen[key] {
				return invalid("invalid or duplicate key: " + name)
			}
			seen[key] = true
			keys[i] = key
		}
		// Chords describe simultaneous keys, independent of argument order.
		modifier := func(key string) bool { return key == "ctrl" || key == "alt" || key == "shift" || key == "meta" }
		sort.SliceStable(keys, func(i, j int) bool { return modifier(keys[i]) && !modifier(keys[j]) })
		a.Keys = keys
	} else if len(a.Keys) != 0 {
		return invalid("keys are only valid for key")
	}
	return nil
}

func canonicalKey(name string) string {
	key := strings.ToLower(name)
	if len(key) == 1 && ((key[0] >= 'a' && key[0] <= 'z') || (key[0] >= '0' && key[0] <= '9')) {
		return key
	}
	switch key {
	case "control":
		return "ctrl"
	case "option":
		return "alt"
	case "command", "cmd", "win", "windows", "super":
		return "meta"
	case "return":
		return "enter"
	case "esc":
		return "escape"
	case "del":
		return "delete"
	case "pgup":
		return "pageup"
	case "pgdn", "pgdown":
		return "pagedown"
	case "arrowleft", "arrowright", "arrowup", "arrowdown":
		return strings.TrimPrefix(key, "arrow")
	case "ctrl", "alt", "shift", "meta", "enter", "tab", "escape", "backspace", "delete", "space", "left", "right", "up", "down", "home", "end", "pageup", "pagedown", "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12":
		return key
	}
	return ""
}
