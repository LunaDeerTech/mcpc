// Package computer implements desktop operations on Luna's primary display.
package computer

import (
	"context"
	"image"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// Backend receives validated actions in physical primary-display pixels.
// Each Action must release pressed inputs on all exit paths. Status must not
// prompt for OS permissions; unavailable sessions are reported in Reason.
type Backend interface {
	Status(context.Context) (protocol.ComputerStatus, error)
	Screenshot(context.Context) (image.Image, error)
	Action(context.Context, protocol.ComputerActionRequest) error
}

func NewBackend() Backend { return newBackend() }
