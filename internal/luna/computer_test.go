package luna

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/computer"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

type runtimeComputerBackend struct {
	statusCalls atomic.Int32
	actionCalls atomic.Int32
	status      protocol.ComputerStatus
	action      func(context.Context, protocol.ComputerActionRequest) error
}

func (b *runtimeComputerBackend) Status(context.Context) (protocol.ComputerStatus, error) {
	b.statusCalls.Add(1)
	return b.status, nil
}

func (b *runtimeComputerBackend) Screenshot(context.Context) (image.Image, error) {
	return image.NewRGBA(image.Rect(0, 0, b.status.Width, b.status.Height)), nil
}

func (b *runtimeComputerBackend) Action(ctx context.Context, action protocol.ComputerActionRequest) error {
	b.actionCalls.Add(1)
	if b.action != nil {
		return b.action(ctx, action)
	}
	return nil
}

func newRuntimeComputer(t *testing.T) (*Runtime, *runtimeComputerBackend) {
	t.Helper()
	r := NewRuntime()
	t.Cleanup(r.Close)
	b := &runtimeComputerBackend{status: protocol.ComputerStatus{Platform: "test", Backend: "test", CaptureAvailable: true, InputAvailable: true, Width: 8, Height: 6}}
	r.computer = computer.NewWithBackend(b)
	return r, b
}

func runtimeComputerRequest(payload string) protocol.Request {
	return protocol.Request{ProjectID: "project", MountID: "mount", Permissions: map[string]bool{"computer_use": true}, Payload: json.RawMessage(payload)}
}

func TestRuntimeComputerPermissionAndIdentity(t *testing.T) {
	r, backend := newRuntimeComputer(t)
	for _, operation := range []string{"computer_status", "computer_screenshot", protocol.ComputerScreenshotRegion, "computer_action", protocol.ComputerActionObserve} {
		t.Run(operation, func(t *testing.T) {
			request := runtimeComputerRequest(`{"action":"type","text":"hello"}`)
			request.Permissions = map[string]bool{"read": true, "write": true, "execute": true}
			result := r.Handle(context.Background(), operation, request)
			if result.OK || result.Code != "PERMISSION_DENIED" {
				t.Fatalf("filesystem permissions must not authorize desktop input: %#v", result)
			}
			for _, identity := range []string{"project", "mount"} {
				request = runtimeComputerRequest(`{}`)
				if identity == "project" {
					request.ProjectID = ""
				} else {
					request.MountID = ""
				}
				result = r.Handle(context.Background(), operation, request)
				if result.OK || result.Code != "INVALID_MOUNT" {
					t.Fatalf("missing %s identity must be rejected: %#v", identity, result)
				}
			}
		})
	}
	if got := backend.statusCalls.Load(); got != 0 {
		t.Fatalf("rejected requests reached desktop backend %d times", got)
	}
	// Desktop permission is device-wide and does not require a filesystem path.
	result := r.Handle(context.Background(), "computer_status", runtimeComputerRequest(`{}`))
	if !result.OK {
		t.Fatalf("authorized desktop without mount path failed: %#v", result)
	}
	var status protocol.ComputerStatus
	if err := json.Unmarshal(result.Payload, &status); err != nil || status.Width != 8 || !status.InputAvailable {
		t.Fatalf("incorrect status: %s (%v)", result.Payload, err)
	}
	result = r.Handle(context.Background(), "computer_screenshot", runtimeComputerRequest(`{}`))
	if !result.OK {
		t.Fatalf("screenshot failed: %#v", result)
	}
	var shot protocol.ComputerScreenshot
	if err := json.Unmarshal(result.Payload, &shot); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(shot.Data))
	if err != nil || img.Bounds().Dx() != 8 || img.Bounds().Dy() != 6 || shot.CoordinateSpace != "primary_display_pixels" {
		t.Fatalf("incorrect screenshot: %#v (%v)", shot, err)
	}
}

func TestRuntimeComputerValidatesAndTypesUnicode(t *testing.T) {
	r, backend := newRuntimeComputer(t)
	for _, payload := range []string{
		`{"action":"click"}`,
		`{"action":"click","x":8,"y":0}`,
		`{"action":"drag","x":0,"y":0,"to_x":1}`,
		`{"action":"type","text":5}`,
		`{"action":"type","text":"hello","keys":["enter"]}`,
		`{"action":"key","keys":["ctrl","CTRL"]}`,
		`{"action":"scroll","x":0,"y":0,"delta_y":101}`,
		`{"action":"press"}`,
		`{`,
	} {
		result := r.Handle(context.Background(), "computer_action", runtimeComputerRequest(payload))
		if result.OK || result.Code != "INVALID_ARGUMENT" {
			t.Errorf("invalid action %s: %#v", payload, result)
		}
	}
	if got := backend.actionCalls.Load(); got != 0 {
		t.Fatalf("invalid requests injected %d actions", got)
	}
	var received protocol.ComputerActionRequest
	backend.action = func(_ context.Context, action protocol.ComputerActionRequest) error {
		received = action
		return nil
	}
	result := r.Handle(context.Background(), "computer_action", runtimeComputerRequest(`{"action":"type","text":"你好，Luna 🌙"}`))
	if !result.OK || received.Text != "你好，Luna 🌙" {
		t.Fatalf("Unicode action changed: %#v, received %#v", result, received)
	}
	backend.status.InputAvailable = false
	backend.status.Reason = "grant accessibility permission"
	result = r.Handle(context.Background(), "computer_action", runtimeComputerRequest(`{"action":"key","keys":["enter"]}`))
	if result.OK || result.Code != "DESKTOP_UNAVAILABLE" || backend.actionCalls.Load() != 1 {
		t.Fatalf("unavailable input must not inject keys: %#v", result)
	}
}

func TestRuntimeComputerCancellationDoesNotInjectQueuedInput(t *testing.T) {
	r, backend := newRuntimeComputer(t)
	started := make(chan struct{})
	backend.action = func(ctx context.Context, _ protocol.ComputerActionRequest) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	firstDone := make(chan protocol.Response, 1)
	go func() {
		firstDone <- r.Handle(firstCtx, "computer_action", runtimeComputerRequest(`{"action":"key","keys":["enter"]}`))
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first action did not reach backend")
	}
	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelSecond()
	second := r.Handle(secondCtx, "computer_action", runtimeComputerRequest(`{"action":"type","text":"must not appear"}`))
	if second.OK || second.Code != "TIMEOUT" {
		t.Fatalf("queued action did not time out: %#v", second)
	}
	cancelFirst()
	select {
	case first := <-firstDone:
		if first.OK || first.Code != "CANCELED" {
			t.Fatalf("active action lost cancellation: %#v", first)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active action did not cancel")
	}
	if backend.actionCalls.Load() != 1 || backend.statusCalls.Load() != 1 {
		t.Fatal("queued canceled action reached the backend")
	}
	// The serialization slot is released even when the active action failed.
	result := r.Handle(context.Background(), "computer_status", runtimeComputerRequest(`{}`))
	if !result.OK {
		t.Fatalf("cancellation left desktop locked: %#v", result)
	}
}
