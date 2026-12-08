package luna

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// Keep a handoff across WebSocket reconnects. A duplicate message must not
// stop Luna a second time while the first installer is getting ready to restart it.
type updateControl struct {
	mu         sync.Mutex
	launchedID string
	launchedAt time.Time
}

func (c *Client) handleLunaUpdate(ctx context.Context, data json.RawMessage) protocol.Response {
	var request protocol.LunaUpdateRequest
	if err := json.Unmarshal(data, &request); err != nil {
		return failure("INVALID_REQUEST", "invalid Luna update request")
	}
	if err := request.Validate(); err != nil {
		return failure("INVALID_REQUEST", err.Error())
	}
	if cmp, ok := protocol.CompareLunaVersions(c.Version, request.Version); !ok || cmp >= 0 {
		return failure("UPDATE_VERSION", "target must be a newer release than the running Luna")
	}
	if !c.update.mu.TryLock() {
		return failure("UPDATE_BUSY", "a Luna update is being prepared")
	}
	defer c.update.mu.Unlock()
	if c.update.launchedID != "" {
		report := readLunaUpdateFailure(c.ConfigPath)
		failed := report != nil && report.ID == c.update.launchedID
		if c.update.launchedID == request.ID {
			if failed {
				return failure("UPDATE_FAILED", report.Message)
			}
			return protocol.Response{OK: true}
		}
		if !failed && time.Since(c.update.launchedAt) < 10*time.Minute {
			return failure("UPDATE_BUSY", "a Luna update is already restarting this device")
		}
	}
	if err := launchLunaUpdate(ctx, c.ConfigPath, c.Config.TerraURL, request); err != nil {
		return failure("UPDATE_FAILED", err.Error())
	}
	c.update.launchedID, c.update.launchedAt = request.ID, time.Now()
	return protocol.Response{OK: true}
}
