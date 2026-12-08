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
	return protocol.ComputerStatus{Platform: runtime.GOOS, Backend: "unsupported", Reason: "computer use requires macOS, Windows, or a supported Linux desktop (X11 or Sway)"}, nil
}
func (unsupportedBackend) Screenshot(context.Context) (image.Image, error) {
	return nil, ErrUnavailable
}
func (unsupportedBackend) Action(context.Context, protocol.ComputerActionRequest) error {
	return ErrUnavailable
}
