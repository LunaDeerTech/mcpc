package terra

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	_ "image/jpeg"
	_ "image/png"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type computerActionArgs struct {
	MountID string `json:"mount_id" jsonschema:"authorized mount UUID from list_computers; selects the Luna desktop, not a filesystem boundary"`
	protocol.ComputerActionRequest
}

func addComputerTools(s *Server, server *mcp.Server, projectID string, claims *auth.Claims) {
	const scope = "computer.use"
	addToolWithProject(server, projectID, claims, "list_computers", "List desktops authorized for computer use. Choose by luna_id, luna_name, display_name and mount_id. Multiple mounts can refer to the same desktop. Call computer_status to check OS permissions and session availability.", scope, readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, _ struct{}) (any, error) {
		if c == nil || !c.Scopes[scope] {
			return nil, codedError{"PERMISSION_DENIED", "token does not grant computer.use"}
		}
		mounts, err := s.store.ListMountsContext(ctx, p)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0)
		for _, mount := range mounts {
			if !mount.CanComputer {
				continue
			}
			luna, err := s.store.GetLunaContext(ctx, mount.LunaID)
			if err != nil || luna.Revoked {
				continue
			}
			out = append(out, map[string]any{"mount_id": mount.ID, "display_name": mount.Alias, "description": mount.Description, "luna_id": mount.LunaID, "luna_name": mount.LunaName, "os": luna.OS, "online": s.broker.Online(mount.LunaID), "supported": s.broker.HasCapability(mount.LunaID, "computer_use")})
		}
		return map[string]any{"computers": out}, nil
	})
	addToolWithProject(server, projectID, claims, "computer_status", "Check the Luna primary desktop's capture/input availability, pixel dimensions and setup diagnostics. Does not request OS permissions. Desktop operations affect the whole active desktop, outside the mount directory.", scope, readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in mountArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "computer_status", scope, struct{}{})
	})
	actionAnnotations := &mcp.ToolAnnotations{DestructiveHint: boolPointer(true), OpenWorldHint: boolPointer(true)}
	addToolWithProject(server, projectID, claims, "computer_action", "Operate the Luna primary desktop. First inspect computer_screenshot. Mouse x/y and drag to_x/to_y are unscaled screenshot pixels, relative to the primary display. Mouse actions require x/y; scroll deltas are wheel ticks (positive right/down, max 100). key presses and releases a chord; type enters Unicode text. Calls are serialized per Luna. Capture another screenshot to verify the result. Do not automatically retry a timed-out input action: its outcome may be unknown.", scope, actionAnnotations, func(ctx context.Context, c *auth.Claims, p string, in computerActionArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "computer_action", scope, in.ComputerActionRequest)
	})
	meta := mcp.Meta{"securitySchemes": []any{map[string]any{"type": "oauth2", "scopes": []string{scope}}}}
	mcp.AddTool[mountArgs, any](server, &mcp.Tool{Name: "computer_screenshot", Description: "Capture the Luna primary display as an MCP image with pixel dimensions. Image pixels map directly to computer_action coordinates, without resizing. Requires OS screen capture permission and an active desktop. Screenshots are not saved to disk by MCPC.", Annotations: readOnlyAnnotations(), Meta: meta}, func(ctx context.Context, _ *mcp.CallToolRequest, in mountArgs) (*mcp.CallToolResult, any, error) {
		raw, err := s.callRaw(ctx, claims, projectID, in.MountID, "computer_screenshot", scope, struct{}{})
		if err != nil {
			return nil, nil, err
		}
		var shot protocol.ComputerScreenshot
		if err := json.Unmarshal(raw, &shot); err != nil {
			return nil, nil, codedError{"INVALID_RESPONSE", "invalid screenshot response from Luna"}
		}
		return computerImageResult(shot)
	})
}

func boolPointer(v bool) *bool { return &v }

func computerImageResult(shot protocol.ComputerScreenshot) (*mcp.CallToolResult, any, error) {
	invalid := func() (*mcp.CallToolResult, any, error) {
		return nil, nil, codedError{"INVALID_RESPONSE", "invalid screenshot image or dimensions from Luna"}
	}
	if len(shot.Data) == 0 || len(shot.Data) > protocol.MaxComputerImageBytes || (shot.MIMEType != "image/png" && shot.MIMEType != "image/jpeg") || shot.CoordinateSpace != "primary_display_pixels" {
		return invalid()
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(shot.Data))
	if err != nil || cfg.Width != shot.Width || cfg.Height != shot.Height || shot.MIMEType != "image/"+format || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 64<<20 {
		return invalid()
	}
	metadata := map[string]any{"width": shot.Width, "height": shot.Height, "coordinate_space": shot.CoordinateSpace, "mime_type": shot.MIMEType}
	text, _ := json.Marshal(metadata)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}, &mcp.ImageContent{Data: shot.Data, MIMEType: shot.MIMEType}}}, metadata, nil
}
