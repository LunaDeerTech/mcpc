package computer

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

type testBackend struct {
	status      protocol.ComputerStatus
	img         image.Image
	action      func(context.Context, protocol.ComputerActionRequest) error
	statusCalls atomic.Int32
	actionCalls atomic.Int32
}

func (b *testBackend) Status(context.Context) (protocol.ComputerStatus, error) {
	b.statusCalls.Add(1)
	return b.status, nil
}
func (b *testBackend) Screenshot(context.Context) (image.Image, error) { return b.img, nil }
func (b *testBackend) Action(ctx context.Context, a protocol.ComputerActionRequest) error {
	b.actionCalls.Add(1)
	if b.action != nil {
		return b.action(ctx, a)
	}
	return nil
}

func testCoordinate(v int) *int { return &v }

func TestActionValidation(t *testing.T) {
	chord := protocol.ComputerActionRequest{Action: "key", Keys: []string{"a", "CTRL", "shift"}}
	if err := ValidateAction(&chord, 100, 80); err != nil || len(chord.Keys) != 3 || chord.Keys[0] != "ctrl" || chord.Keys[1] != "shift" || chord.Keys[2] != "a" {
		t.Fatalf("chord modifiers must be normalized and pressed first: %v (%v)", chord.Keys, err)
	}
	for _, a := range []protocol.ComputerActionRequest{
		{Action: "click", X: testCoordinate(0), Y: testCoordinate(0)},
		{Action: "drag", X: testCoordinate(20), Y: testCoordinate(30), ToX: testCoordinate(99), ToY: testCoordinate(79)},
		{Action: "scroll", X: testCoordinate(20), Y: testCoordinate(30), DeltaY: -100},
		{Action: "type", Text: "中文 🙂\nhello"},
		{Action: "key", Keys: []string{"CTRL", "a"}},
	} {
		if err := ValidateAction(&a, 100, 80); err != nil {
			t.Errorf("%+v: %v", a, err)
		}
	}
	for _, a := range []protocol.ComputerActionRequest{
		{Action: "click"},
		{Action: "move", X: testCoordinate(-1), Y: testCoordinate(0)},
		{Action: "move", X: testCoordinate(100), Y: testCoordinate(0)},
		{Action: "drag", X: testCoordinate(0), Y: testCoordinate(0)},
		{Action: "drag", X: testCoordinate(0), Y: testCoordinate(0), ToX: testCoordinate(1), ToY: testCoordinate(80)},
		{Action: "scroll", X: testCoordinate(0), Y: testCoordinate(0)},
		{Action: "scroll", X: testCoordinate(0), Y: testCoordinate(0), DeltaX: 101},
		{Action: "click", X: testCoordinate(0), Y: testCoordinate(0), Button: "unknown"},
		{Action: "click", X: testCoordinate(0), Y: testCoordinate(0), Text: "mixed input"},
		{Action: "key", Keys: []string{"ctrl", "CTRL"}},
		{Action: "key", Keys: []string{"shell-command"}},
		{Action: "type", Text: "\x00"},
		{Action: "type", Text: string(bytes.Repeat([]byte("a"), 16385))},
		{Action: "type", Text: "hello", X: testCoordinate(0)},
		{Action: "type", Text: "hello", Keys: []string{"enter"}},
		{Action: "type", Text: "hello", ToX: testCoordinate(0)},
		{Action: "move", X: testCoordinate(0), Y: testCoordinate(0), Button: "left"},
		{Action: "launch"},
	} {
		if err := ValidateAction(&a, 100, 80); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("accepted invalid action %+v: %v", a, err)
		}
	}
}

func TestControllerSerializesAndCancelsWaitingInput(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	b := &testBackend{status: protocol.ComputerStatus{Width: 100, Height: 80, InputAvailable: true}, action: func(context.Context, protocol.ComputerActionRequest) error {
		close(started)
		<-release
		return nil
	}}
	c := NewWithBackend(b)
	done := make(chan error, 1)
	go func() {
		_, err := c.Handle(context.Background(), "computer_action", protocol.ComputerRequest{ComputerActionRequest: protocol.ComputerActionRequest{Action: "type", Text: "first"}})
		done <- err
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := c.Handle(ctx, "computer_action", protocol.ComputerRequest{ComputerActionRequest: protocol.ComputerActionRequest{Action: "type", Text: "must never type"}})
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting action: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if b.actionCalls.Load() != 1 || b.statusCalls.Load() != 1 {
		t.Fatal("canceled waiter reached desktop backend")
	}
}

func TestControllerScreenshotCoordinatesAndAvailability(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 32, 24))
	img.Set(17, 9, color.RGBA{R: 255, A: 255})
	b := &testBackend{status: protocol.ComputerStatus{Width: 32, Height: 24, CaptureAvailable: true}, img: img}
	c := NewWithBackend(b)
	out, err := c.Handle(context.Background(), "computer_screenshot", protocol.ComputerRequest{})
	if err != nil {
		t.Fatal(err)
	}
	shot := out.(protocol.ComputerScreenshot)
	decoded, err := png.Decode(bytes.NewReader(shot.Data))
	if err != nil {
		t.Fatal(err)
	}
	r, g, _, _ := decoded.At(17, 9).RGBA()
	if shot.Width != 32 || shot.Height != 24 || shot.CoordinateSpace != "primary_display_pixels" || r != 65535 || g != 0 {
		t.Fatalf("screenshot altered coordinates: %+v", shot)
	}
	_, err = c.Handle(context.Background(), "computer_action", protocol.ComputerRequest{ComputerActionRequest: protocol.ComputerActionRequest{Action: "type", Text: "test"}})
	if !errors.Is(err, ErrUnavailable) || b.actionCalls.Load() != 0 {
		t.Fatal("input without desktop permission was not rejected")
	}
	b.status.InputAvailable = true
	_, err = c.Handle(context.Background(), "computer_action", protocol.ComputerRequest{ComputerActionRequest: protocol.ComputerActionRequest{Action: "click"}})
	if !errors.Is(err, ErrInvalidArgument) || b.actionCalls.Load() != 0 {
		t.Fatal("invalid action reached backend")
	}
}

func TestScreenshotFallsBackWithoutResizing(t *testing.T) {
	// Incompressible RGB exceeds the PNG transport cap but fits as JPEG.
	img := image.NewRGBA(image.Rect(0, 0, 1500, 1000))
	var state uint32 = 42
	for i := range img.Pix {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		img.Pix[i] = byte(state)
		if i%4 == 3 {
			img.Pix[i] = 255
		}
	}
	b := &testBackend{status: protocol.ComputerStatus{Width: 1500, Height: 1000, CaptureAvailable: true}, img: img}
	out, err := NewWithBackend(b).Handle(context.Background(), "computer_screenshot", protocol.ComputerRequest{})
	if err != nil {
		t.Fatal(err)
	}
	shot := out.(protocol.ComputerScreenshot)
	if shot.MIMEType != "image/jpeg" || len(shot.Data) > protocol.MaxComputerImageBytes || shot.Width != 1500 || shot.Height != 1000 {
		t.Fatalf("invalid fallback metadata: %s %dx%d %d bytes", shot.MIMEType, shot.Width, shot.Height, len(shot.Data))
	}
}

func TestRegionRequiresMatchingDisplayAndValidBounds(t *testing.T) {
	b := &testBackend{status: protocol.ComputerStatus{Width: 100, Height: 80, CaptureAvailable: true}, img: image.NewRGBA(image.Rect(0, 0, 90, 70))}
	c := NewWithBackend(b)
	for _, tc := range []struct {
		region *protocol.ComputerRegion
		want   error
	}{
		{nil, ErrInvalidArgument},
		{&protocol.ComputerRegion{Width: 1, Height: 0}, ErrInvalidArgument},
		{&protocol.ComputerRegion{X: math.MaxInt, Width: 2, Height: 1}, ErrInvalidArgument},
		{&protocol.ComputerRegion{Width: 90, Height: 70}, ErrUnavailable},
	} {
		req := protocol.ComputerRequest{ComputerScreenshotRequest: protocol.ComputerScreenshotRequest{Region: tc.region}}
		if _, err := c.Handle(context.Background(), protocol.ComputerScreenshotRegion, req); !errors.Is(err, tc.want) {
			t.Errorf("region %+v: got %v, want %v", tc.region, err, tc.want)
		}
	}
}

func TestActionObservationFailureKeepsInputOutcome(t *testing.T) {
	b := &testBackend{status: protocol.ComputerStatus{Width: 32, Height: 24, InputAvailable: true}}
	c := NewWithBackend(b)
	request := protocol.ComputerRequest{ComputerActionRequest: protocol.ComputerActionRequest{Action: "key", Keys: []string{"enter"}}}
	if _, err := c.Handle(context.Background(), protocol.ComputerActionObserve, request); !errors.Is(err, ErrUnavailable) || b.actionCalls.Load() != 0 {
		t.Fatalf("input delivered when capture permission was already unavailable: %v", err)
	}
	b.status.CaptureAvailable = true
	out, err := c.Handle(context.Background(), protocol.ComputerActionObserve, request)
	if err != nil {
		t.Fatal(err)
	}
	result := out.(protocol.ComputerActionResult)
	if !result.Completed || result.Action != "key" || result.Screenshot != nil || result.ScreenshotError == "" || b.actionCalls.Load() != 1 {
		t.Fatalf("lost outcome after a capture failure: %#v, input count %d", result, b.actionCalls.Load())
	}
}
