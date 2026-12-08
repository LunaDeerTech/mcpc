package luna

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestRemoteUpdateHandoffGuards(t *testing.T) {
	const id = "53cb53c4-0c56-456f-aa68-3968684b9152"
	c := &Client{Version: "1.9.0", ConfigPath: filepath.Join(t.TempDir(), "config.json")}
	c.update.launchedID, c.update.launchedAt = id, time.Now()
	for _, tc := range []struct {
		id, version, digest, wantCode string
	}{
		{id, "1.10.0", strings.Repeat("a", 64), ""}, // Same handoff, already accepted.
		{"a12a1dca-13be-4097-9d03-8d68b2971d90", "1.10.0", strings.Repeat("a", 64), "UPDATE_BUSY"},
		{id, "1.8.99", strings.Repeat("a", 64), "UPDATE_VERSION"},
		{id, "1.9.0", strings.Repeat("a", 64), "UPDATE_VERSION"},
		{id, "dev", strings.Repeat("a", 64), "INVALID_REQUEST"},
		{id, "1.10.0", strings.Repeat("x", 64), "INVALID_REQUEST"},
		{"", "1.10.0", strings.Repeat("a", 64), "INVALID_REQUEST"},
	} {
		payload, err := json.Marshal(protocol.LunaUpdateRequest{ID: tc.id, Version: tc.version, SHA256: tc.digest})
		if err != nil {
			t.Fatal(err)
		}
		got := c.handleLunaUpdate(context.Background(), payload)
		if got.OK != (tc.wantCode == "") || got.Code != tc.wantCode {
			t.Errorf("target %q, request %q: got %+v, want code %q", tc.version, tc.id, got, tc.wantCode)
		}
	}
}

func TestMountRequestCannotInvokeLunaUpdater(t *testing.T) {
	req := protocol.Request{
		MountPath:   t.TempDir(),
		Permissions: map[string]bool{"read": true, "write": true, "execute": true, "computer_use": true},
	}
	r := &Runtime{}
	if result := r.Handle(context.Background(), protocol.TypeLunaUpdate, req); result.Code != "UNKNOWN_OPERATION" {
		t.Fatalf("project operation reached a device control handler: %+v", result)
	}
}
