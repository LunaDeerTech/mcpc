package terra

import (
	"context"

	"github.com/LunaDeerTech/mcpc/internal/auth"
)

var projectToolScopes = []string{"files.read", "files.write", "commands.execute", "http.fetch", "tunnels.manage", "computer.use"}

type toolMount struct {
	MountID     string `json:"mount_id"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	LunaID      string `json:"luna_id"`
	LunaName    string `json:"luna_name"`
	Path        string `json:"path"`
	OS          string `json:"os"`
	Read        bool   `json:"read"`
	Write       bool   `json:"write"`
	Execute     bool   `json:"execute"`
	HTTPFetch   bool   `json:"http_fetch"`
	Tunnel      bool   `json:"tunnel"`
	ComputerUse bool   `json:"computer_use"`
	Online      bool   `json:"online"`
	Shell       string `json:"shell,omitempty" jsonschema:"command interpreter reported by an online Luna when execution is authorized"`
}

type toolMountList struct {
	ProjectID string      `json:"project_id"`
	Mounts    []toolMount `json:"mounts"`
}

func (s *Server) listToolMounts(ctx context.Context, claims *auth.Claims, projectID string, _ struct{}) (any, error) {
	mounts, err := s.store.ListMountsContext(ctx, projectID)
	if err != nil {
		return nil, err
	}
	items := make([]toolMount, 0, len(mounts))
	for _, m := range mounts {
		read := m.CanRead && claims.Scopes["files.read"]
		write := m.CanWrite && claims.Scopes["files.write"]
		execute := m.CanExec && claims.Scopes["commands.execute"]
		httpFetch := m.CanHTTP && claims.Scopes["http.fetch"]
		tunnel := m.CanTunnel && claims.Scopes["tunnels.manage"]
		computer := m.CanComputer && claims.Scopes["computer.use"]
		if m.LunaRevoked || !(read || write || execute || httpFetch || tunnel || computer) {
			continue
		}
		status, online := s.broker.Status(m.LunaID)
		item := toolMount{
			MountID: m.ID, DisplayName: m.Alias, Description: m.Description,
			LunaID: m.LunaID, LunaName: m.LunaName, Path: m.Path, OS: m.LunaOS,
			Read: read, Write: write, Execute: execute, HTTPFetch: httpFetch,
			Tunnel: tunnel, ComputerUse: computer, Online: online,
		}
		if execute && online {
			item.Shell = status.Shell
		}
		items = append(items, item)
	}
	return toolMountList{ProjectID: projectID, Mounts: items}, nil
}
