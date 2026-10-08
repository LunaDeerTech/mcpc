//go:build !darwin && !windows && !linux

package computer

import (
	"context"
	"image"
	"runtime"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

type unsupportedBackend struct{}

func newBackend() Backend { return unsupportedBackend{} }
func (unsupportedBackend) Status(context.Context) (protocol.ComputerStatus, error) {
	return protocol.ComputerStatus{Platform: runtime.GOOS, Backend: "unsupported", Reason: "computer use is supported on macOS, Windows, and Linux X11"}, nil
}
func (unsupportedBackend) Screenshot(context.Context) (image.Image, error) {
	return nil, ErrUnavailable
}
func (unsupportedBackend) Action(context.Context, protocol.ComputerActionRequest) error {
	return ErrUnavailable
}
