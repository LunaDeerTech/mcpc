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
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type computerActionArgs struct {
	MountID string `json:"mount_id" jsonschema:"authorized mount UUID from list_computers; selects the Luna desktop, not a filesystem boundary"`
	protocol.ComputerActionRequest
	ReturnScreenshot bool `json:"return_screenshot,omitempty" jsonschema:"return a full screenshot immediately after the action in the same desktop operation"`
}

var computerActionInputSchema = func() *jsonschema.Schema {
	schema, err := jsonschema.For[computerActionArgs](nil)
	if err != nil {
		panic(err)
	}
	schema.Properties["action"].Enum = []any{"move", "click", "double_click", "drag", "scroll", "key", "type"}
	schema.Properties["button"].Enum = []any{"left", "middle", "right"}
	return schema
}()

type computerScreenshotArgs struct {
	MountID string `json:"mount_id" jsonschema:"authorized mount UUID from list_computers"`
	protocol.ComputerScreenshotRequest
}

func addComputerTools(s *Server, server *mcp.Server, projectID string, claims *auth.Claims) {
	const scope = "computer.use"
	if claims == nil || !claims.Scopes[scope] {
		return
	}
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
			out = append(out, map[string]any{
				"mount_id": mount.ID, "display_name": mount.Alias, "description": mount.Description,
				"luna_id": mount.LunaID, "luna_name": mount.LunaName, "os": luna.OS,
				"online":                     s.broker.Online(mount.LunaID),
				"supported":                  s.broker.HasCapability(mount.LunaID, "computer_use"),
				"supports_screenshot_region": s.broker.HasCapability(mount.LunaID, protocol.ComputerScreenshotRegion),
				"supports_action_screenshot": s.broker.HasCapability(mount.LunaID, protocol.ComputerActionObserve),
			})
		}
		return map[string]any{"computers": out}, nil
	})
	addToolWithProject(server, projectID, claims, "computer_status", "Check the Luna primary desktop's capture/input availability, pixel dimensions and setup diagnostics. Does not request OS permissions. Desktop operations affect the whole active desktop, outside the mount directory.", scope, readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in mountArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "computer_status", scope, struct{}{})
	})
	actionAnnotations := &mcp.ToolAnnotations{DestructiveHint: boolPointer(true), OpenWorldHint: boolPointer(true)}
	meta := mcp.Meta{"securitySchemes": []any{map[string]any{"type": "oauth2", "scopes": []string{scope}}}}
	mcp.AddTool[computerActionArgs, any](server, &mcp.Tool{Name: "computer_action", InputSchema: computerActionInputSchema, Description: "Operate the Luna primary desktop. Mouse x/y and drag to_x/to_y use unscaled primary-display pixels. Add the origin of a cropped screenshot to image-local positions. Scroll uses wheel ticks (positive right/down, max 100). key sends a chord; type enters Unicode text. Set return_screenshot to observe the desktop after input in the same call. If completed is true but screenshot_error is present, use computer_screenshot to observe. Do not retry input automatically after a timeout or lost connection.", Annotations: actionAnnotations, Meta: meta}, func(ctx context.Context, _ *mcp.CallToolRequest, in computerActionArgs) (*mcp.CallToolResult, any, error) {
		if !in.ReturnScreenshot {
			out, err := s.call(ctx, claims, projectID, in.MountID, "computer_action", scope, in.ComputerActionRequest)
			return nil, out, err
		}
		raw, err := s.callRaw(ctx, claims, projectID, in.MountID, protocol.ComputerActionObserve, scope, in.ComputerActionRequest)
		if err != nil {
			return nil, nil, err
		}
		return computerActionObservation(raw, in.Action)
	})
	mcp.AddTool[computerScreenshotArgs, any](server, &mcp.Tool{Name: "computer_screenshot", Description: "Capture the primary display or an optional pixel region. The image is unscaled. For a region, add origin_x and origin_y to image-local coordinates before calling computer_action. Requires OS capture permission and an active desktop.", Annotations: readOnlyAnnotations(), Meta: meta}, func(ctx context.Context, _ *mcp.CallToolRequest, in computerScreenshotArgs) (*mcp.CallToolResult, any, error) {
		operation := "computer_screenshot"
		if in.Region != nil {
			operation = protocol.ComputerScreenshotRegion
		}
		raw, err := s.callRaw(ctx, claims, projectID, in.MountID, operation, scope, in.ComputerScreenshotRequest)
		if err != nil {
			return nil, nil, err
		}
		var shot protocol.ComputerScreenshot
		if err := json.Unmarshal(raw, &shot); err != nil {
			return nil, nil, codedError{"INVALID_RESPONSE", "invalid screenshot response from Luna"}
		}
		return computerImageResult(shot, in.Region)
	})
}

func boolPointer(v bool) *bool { return &v }

func computerActionObservation(raw json.RawMessage, action string) (*mcp.CallToolResult, any, error) {
	var result protocol.ComputerActionResult
	if err := json.Unmarshal(raw, &result); err != nil {
		// A malformed image (e.g. invalid base64) can stop decoding before the
		// receipt fields. Recover them independently, in any field order.
		var receipt struct {
			Action    string `json:"action"`
			Completed bool   `json:"completed"`
		}
		result = protocol.ComputerActionResult{}
		if json.Unmarshal(raw, &receipt) == nil {
			result.Action, result.Completed = receipt.Action, receipt.Completed
		}
	}
	if !result.Completed || result.Action == "" || result.Action != action {
		return nil, nil, codedError{"INVALID_RESPONSE", "invalid action completion from Luna; input outcome is unknown"}
	}
	metadata := map[string]any{"action": action, "completed": true}
	if result.Screenshot != nil && result.ScreenshotError == "" && addImageMetadata(*result.Screenshot, nil, metadata) == nil {
		return imageToolResult(*result.Screenshot, metadata)
	}
	if result.Screenshot == nil && result.ScreenshotError != "" {
		metadata["screenshot_error"] = result.ScreenshotError
	} else {
		metadata["screenshot_error"] = "invalid or missing screenshot from Luna"
	}
	return nil, metadata, nil
}

func computerImageResult(shot protocol.ComputerScreenshot, region *protocol.ComputerRegion) (*mcp.CallToolResult, any, error) {
	metadata := map[string]any{}
	if err := addImageMetadata(shot, region, metadata); err != nil {
		return nil, nil, err
	}
	return imageToolResult(shot, metadata)
}

func addImageMetadata(shot protocol.ComputerScreenshot, region *protocol.ComputerRegion, metadata map[string]any) error {
	invalid := codedError{"INVALID_RESPONSE", "invalid screenshot image or dimensions from Luna"}
	if len(shot.Data) == 0 || len(shot.Data) > protocol.MaxComputerImageBytes || (shot.MIMEType != "image/png" && shot.MIMEType != "image/jpeg") || shot.CoordinateSpace != "primary_display_pixels" {
		return invalid
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(shot.Data))
	if err != nil || cfg.Width != shot.Width || cfg.Height != shot.Height || shot.MIMEType != "image/"+format || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 64<<20 {
		return invalid
	}
	// DecodeConfig only reads the header. Luna's Go encoders always end PNG
	// at IEND and JPEG at EOI, so also reject incomplete transfers without
	// allocating a second, potentially 64-megapixel pixel buffer in Terra.
	switch format {
	case "png":
		if !bytes.HasSuffix(shot.Data, []byte("\x00\x00\x00\x00IEND\xae\x42\x60\x82")) {
			return invalid
		}
	case "jpeg":
		if !bytes.HasSuffix(shot.Data, []byte{0xff, 0xd9}) {
			return invalid
		}
	}
	if region != nil {
		if shot.OriginX != region.X || shot.OriginY != region.Y || shot.Width != region.Width || shot.Height != region.Height || shot.OriginX < 0 || shot.OriginY < 0 {
			return invalid
		}
		metadata["origin_x"], metadata["origin_y"] = shot.OriginX, shot.OriginY
	} else if shot.OriginX != 0 || shot.OriginY != 0 {
		return invalid
	}
	metadata["width"], metadata["height"] = shot.Width, shot.Height
	metadata["coordinate_space"], metadata["mime_type"] = shot.CoordinateSpace, shot.MIMEType
	return nil
}

func imageToolResult(shot protocol.ComputerScreenshot, metadata map[string]any) (*mcp.CallToolResult, any, error) {
	text, _ := json.Marshal(metadata)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}, &mcp.ImageContent{Data: shot.Data, MIMEType: shot.MIMEType}}}, metadata, nil
}
