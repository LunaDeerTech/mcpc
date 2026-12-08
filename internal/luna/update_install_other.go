//go:build !darwin && !windows && !linux

package luna

import (
	"context"
	"errors"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func lunaInstallerMode(context.Context, string) (string, error) {
	return "", errors.New("panel updates are unavailable on this platform")
}

func startLunaInstaller(context.Context, string, string, string, string, protocol.LunaUpdateRequest) error {
	return errors.New("panel updates are unavailable on this platform")
}
