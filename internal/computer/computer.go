package computer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

func (c *Controller) Handle(ctx context.Context, operation string, action protocol.ComputerActionRequest) (any, error) {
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
	case "computer_screenshot":
		if !status.CaptureAvailable {
			return nil, fmt.Errorf("%w: %s", ErrUnavailable, status.Reason)
		}
		if err := validDimensions(status.Width, status.Height); err != nil {
			return nil, err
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
		buf := &limitedImageBuffer{}
		mime := "image/png"
		if err := png.Encode(buf, img); err != nil {
			if !errors.Is(err, errImageTooLarge) {
				return nil, err
			}
			mime = "image/jpeg"
			encoded := false
			for _, quality := range []int{85, 65, 45} {
				buf = &limitedImageBuffer{}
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
		return protocol.ComputerScreenshot{MIMEType: mime, Data: buf.Bytes(), Width: bounds.Dx(), Height: bounds.Dy(), CoordinateSpace: "primary_display_pixels"}, nil
	case "computer_action":
		if !status.InputAvailable {
			return nil, fmt.Errorf("%w: %s", ErrUnavailable, status.Reason)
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return map[string]any{"action": action.Action, "completed": true}, nil
	default:
		return nil, fmt.Errorf("%w: unknown operation", ErrInvalidArgument)
	}
}

func validDimensions(width, height int) error {
	if width <= 0 || height <= 0 || width > 16384 || height > 16384 || int64(width)*int64(height) > 64<<20 {
		return fmt.Errorf("%w: invalid or unsupported primary display size", ErrUnavailable)
	}
	return nil
}

var errImageTooLarge = errors.New("screenshot exceeds 4 MiB encoded image limit")

type limitedImageBuffer struct{ bytes.Buffer }

func (b *limitedImageBuffer) Write(p []byte) (int, error) {
	if len(p) > protocol.MaxComputerImageBytes-b.Len() {
		return 0, errImageTooLarge
	}
	return b.Buffer.Write(p)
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
		for i, key := range a.Keys {
			key = strings.ToLower(key)
			if !validKey(key) || seen[key] {
				return invalid("invalid or duplicate key: " + key)
			}
			seen[key] = true
			a.Keys[i] = key
		}
		// Chords describe simultaneous keys, independent of argument order.
		modifier := func(key string) bool { return key == "ctrl" || key == "alt" || key == "shift" || key == "meta" }
		sort.SliceStable(a.Keys, func(i, j int) bool { return modifier(a.Keys[i]) && !modifier(a.Keys[j]) })
	} else if len(a.Keys) != 0 {
		return invalid("keys are only valid for key")
	}
	return nil
}

func validKey(key string) bool {
	if len(key) == 1 && ((key[0] >= 'a' && key[0] <= 'z') || (key[0] >= '0' && key[0] <= '9')) {
		return true
	}
	switch key {
	case "ctrl", "alt", "shift", "meta", "enter", "tab", "escape", "backspace", "delete", "space", "left", "right", "up", "down", "home", "end", "pageup", "pagedown", "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12":
		return true
	}
	return false
}
