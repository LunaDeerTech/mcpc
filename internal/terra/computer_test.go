package terra

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newComputerTestServer(t *testing.T) (*Server, *store.Project, *store.Mount, string, ed25519.PrivateKey) {
	t.Helper()
	s, err := New(Config{PublicURL: "http://127.0.0.1:18180", AdminPassword: "test-secret", DataPath: filepath.Join(t.TempDir(), "computer.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	p, err := s.store.CreateProject("Computer project")
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := s.store.CreateLuna("Computer Luna")
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "test", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	mount, err := s.store.AddMountWithMetadata(p.ID, enrollment.Luna.ID, "/desktop", "Desktop", "Primary workstation", false, false, false, false, false, true)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(s.Handler())
	t.Cleanup(httpServer.Close)
	return s, p, mount, httpServer.URL, private
}

func computerTestClient(t *testing.T, s *Server, projectID string, claims *auth.Claims) *mcp.ClientSession {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "computer-test", Version: "test"}, nil)
	addProjectTools(s, server, projectID, claims)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "computer-client", Version: "test"}, nil)
	clientSession, err := client.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

func callComputerTestTool(t *testing.T, client *mcp.ClientSession, name string, args map[string]any, wantCode string) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError != (wantCode != "") || (wantCode != "" && !bytes.Contains(raw, []byte(wantCode))) {
		t.Fatalf("%s: wanted code %q, got %s", name, wantCode, raw)
	}
	return result
}

func TestComputerToolsSchemaPermissionsAndDiscovery(t *testing.T) {
	s, project, mount, publicURL, private := newComputerTestServer(t)
	claims := &auth.Claims{ClientID: "computer-only", Resource: s.auth.ProjectResource(project.ID), Scopes: map[string]bool{"computer.use": true}}
	client := computerTestClient(t, s, project.ID, claims)
	listed, err := client.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"list_computers", "computer_status", "computer_screenshot", "computer_action"} {
		tool := byName[name]
		if tool == nil || tool.Annotations == nil {
			t.Fatalf("missing computer tool or annotations: %s", name)
		}
		a := tool.Annotations
		if name == "computer_action" {
			if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint || a.OpenWorldHint == nil || !*a.OpenWorldHint || a.IdempotentHint {
				t.Fatalf("input actions have unsafe annotations: %#v", a)
			}
		} else if !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
			t.Fatalf("read tool annotations: %s %#v", name, a)
		}
		meta, _ := json.Marshal(tool.Meta)
		if !bytes.Contains(meta, []byte(`"computer.use"`)) {
			t.Fatalf("tool %s lost OAuth scope metadata: %s", name, meta)
		}
	}
	schemaJSON, err := json.Marshal(byName["computer_action"].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"mount_id", "action", "x", "y", "to_x", "to_y", "button", "delta_x", "delta_y", "keys", "text", "return_screenshot"} {
		if schema.Properties[field] == nil {
			t.Errorf("computer_action schema lost embedded field %s: %s", field, schemaJSON)
		}
	}
	required := map[string]bool{}
	for _, field := range schema.Required {
		required[field] = true
	}
	if !required["mount_id"] || !required["action"] || required["x"] || required["text"] || required["return_screenshot"] {
		t.Fatalf("incorrect required action fields: %s", schemaJSON)
	}
	for field, want := range map[string][]string{
		"action": {"click", "double_click", "drag", "key", "move", "scroll", "type"},
		"button": {"left", "middle", "right"},
	} {
		var property struct{ Enum []string }
		if err := json.Unmarshal(schema.Properties[field], &property); err != nil {
			t.Fatal(err)
		}
		slices.Sort(property.Enum)
		if !slices.Equal(property.Enum, want) {
			t.Errorf("%s enum: got %v, want %v", field, property.Enum, want)
		}
	}

	defaultMount, err := s.store.AddMount(project.ID, mount.LunaID, "/files", true, true, true, true)
	if err != nil {
		t.Fatal(err)
	}
	otherProject, err := s.store.CreateProject("Other project")
	if err != nil {
		t.Fatal(err)
	}
	otherMount, err := s.store.AddMountWithMetadata(otherProject.ID, mount.LunaID, "/other", "Other desktop", "", false, false, false, false, false, true)
	if err != nil {
		t.Fatal(err)
	}
	result := callComputerTestTool(t, client, "list_computers", map[string]any{}, "")
	raw, _ := json.Marshal(result.StructuredContent)
	var discovery struct {
		Computers []struct {
			MountID   string `json:"mount_id"`
			LunaID    string `json:"luna_id"`
			LunaName  string `json:"luna_name"`
			Online    bool   `json:"online"`
			Supported bool   `json:"supported"`
		} `json:"computers"`
	}
	if err := json.Unmarshal(raw, &discovery); err != nil || len(discovery.Computers) != 1 || discovery.Computers[0].MountID != mount.ID || discovery.Computers[0].LunaID != mount.LunaID || discovery.Computers[0].LunaName != "Computer Luna" || discovery.Computers[0].Online || discovery.Computers[0].Supported {
		t.Fatalf("computer-only scope must discover only this project's enabled desktop: %s (%v)", raw, err)
	}
	for _, name := range []string{"computer_status", "computer_screenshot", "computer_action"} {
		for _, deniedMount := range []*store.Mount{defaultMount, otherMount} {
			args := map[string]any{"mount_id": deniedMount.ID}
			if name == "computer_action" {
				args["action"] = "type"
				args["text"] = "blocked"
			}
			callComputerTestTool(t, client, name, args, "PERMISSION_DENIED")
		}
	}
	noScope := computerTestClient(t, s, project.ID, &auth.Claims{Scopes: map[string]bool{"files.read": true, "commands.execute": true}})
	for _, name := range []string{"list_computers", "computer_status", "computer_screenshot", "computer_action"} {
		args := map[string]any{}
		if name != "list_computers" {
			args["mount_id"] = mount.ID
		}
		if name == "computer_action" {
			args["action"] = "type"
			args["text"] = "blocked"
		}
		if _, err := noScope.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args}); err == nil {
			t.Fatalf("unauthorized %s was registered", name)
		}
	}
	callComputerTestTool(t, client, "computer_status", map[string]any{"mount_id": mount.ID}, "LUNA_OFFLINE")
	oldLuna := connectTestAgent(t, s, publicURL, mount.LunaID, private)
	t.Cleanup(func() { _ = oldLuna.Close(websocket.StatusNormalClosure, "done") })
	callComputerTestTool(t, client, "computer_status", map[string]any{"mount_id": mount.ID}, "COMPUTER_UNSUPPORTED")
}

// Exercise authentication, actual HTTP MCP image encoding, and the signed
// reverse WebSocket without requiring an interactive test desktop.
func TestComputerMCPHTTPRoundTripAndRevocation(t *testing.T) {
	s, project, mount, publicURL, private := newComputerTestServer(t)
	conn := connectTestAgentWithHello(t, s, publicURL, mount.LunaID, private, protocol.Hello{LunaID: mount.LunaID, Name: "Computer Luna", OS: "linux", Arch: "amd64", Version: "test", Capabilities: []string{"computer_use"}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	shot := protocol.ComputerScreenshot{Data: pngBytes.Bytes(), MIMEType: "image/png", Width: 4, Height: 3, CoordinateSpace: "primary_display_pixels"}
	requests := make(chan protocol.Request, 4)
	agentDone := make(chan error, 1)
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				agentDone <- err
				return
			}
			var envelope protocol.Envelope
			if err := json.Unmarshal(data, &envelope); err != nil {
				agentDone <- err
				return
			}
			if envelope.Type != protocol.TypeRequest {
				continue
			}
			var request protocol.Request
			if err := json.Unmarshal(envelope.Payload, &request); err != nil {
				agentDone <- err
				return
			}
			requests <- request
			var payload any
			switch envelope.Operation {
			case "computer_status":
				payload = protocol.ComputerStatus{Platform: "linux", Backend: "test", CaptureAvailable: true, InputAvailable: true, Width: 4, Height: 3}
			case "computer_screenshot":
				payload = shot
			case "computer_action":
				payload = map[string]any{"completed": true}
			default:
				agentDone <- fmt.Errorf("unexpected operation: %s", envelope.Operation)
				return
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				agentDone <- err
				return
			}
			response, err := json.Marshal(protocol.Response{OK: true, Payload: raw})
			if err != nil {
				agentDone <- err
				return
			}
			encoded, err := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: envelope.RequestID, Operation: envelope.Operation, Payload: response})
			if err != nil {
				agentDone <- err
				return
			}
			if err := conn.Write(ctx, websocket.MessageText, encoded); err != nil {
				agentDone <- err
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-agentDone:
		case <-time.After(2 * time.Second):
			t.Error("fake desktop agent did not stop")
		}
	})
	token, _, err := s.auth.IssueMCPTokenContext(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{Timeout: 3 * time.Second}
	t.Cleanup(httpClient.CloseIdleConnections)
	requestID := 0
	callRPC := func(method string, params any) json.RawMessage {
		t.Helper()
		requestID++
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": requestID, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, publicURL+"/mcp/"+project.ID, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		response, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("MCP %s: status=%d body=%s error=%v", method, response.StatusCode, data, err)
		}
		var rpc struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &rpc); err != nil || len(rpc.Error) != 0 || len(rpc.Result) == 0 {
			t.Fatalf("invalid MCP response: %s (%v)", data, err)
		}
		return rpc.Result
	}
	callRPC("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "computer-test", "version": "test"}})
	callTool := func(name string, arguments map[string]any, code string) json.RawMessage {
		t.Helper()
		raw := callRPC("tools/call", map[string]any{"name": name, "arguments": arguments})
		var result struct {
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal(raw, &result); err != nil || result.IsError != (code != "") || (code != "" && !bytes.Contains(raw, []byte(code))) {
			t.Fatalf("tool %s wanted %q, got %s (%v)", name, code, raw, err)
		}
		return raw
	}
	status := callTool("computer_status", map[string]any{"mount_id": mount.ID}, "")
	if !bytes.Contains(status, []byte(`"capture_available":true`)) {
		t.Fatalf("lost desktop status: %s", status)
	}
	screenshot := callTool("computer_screenshot", map[string]any{"mount_id": mount.ID}, "")
	var result struct {
		Content []struct {
			Type     string `json:"type"`
			MIMEType string `json:"mimeType"`
			Data     []byte `json:"data"`
		} `json:"content"`
		StructuredContent map[string]any `json:"structuredContent"`
	}
	if err := json.Unmarshal(screenshot, &result); err != nil {
		t.Fatal(err)
	}
	images := 0
	for _, content := range result.Content {
		if content.Type == "image" {
			images++
			if content.MIMEType != "image/png" || !bytes.Equal(content.Data, pngBytes.Bytes()) {
				t.Fatalf("MCP image bytes changed: %s", screenshot)
			}
		}
	}
	if images != 1 || result.StructuredContent["data"] != nil || result.StructuredContent["width"] != float64(4) || result.StructuredContent["height"] != float64(3) || result.StructuredContent["coordinate_space"] != "primary_display_pixels" {
		t.Fatalf("invalid native image or duplicated base64 payload: %s", screenshot)
	}
	encodedImage := base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	if strings.Count(string(screenshot), encodedImage) != 1 {
		t.Fatalf("image base64 must be encoded exactly once: %s", screenshot)
	}
	// This agent supports full captures only. A regional capture must fail
	// before dispatch so an older agent cannot accidentally send the full screen.
	regionArgs := map[string]any{"mount_id": mount.ID, "region": map[string]int{"x": 0, "y": 0, "width": 1, "height": 1}}
	callTool("computer_screenshot", regionArgs, "COMPUTER_UNSUPPORTED")
	observeArgs := map[string]any{"mount_id": mount.ID, "action": "type", "text": "must not be typed", "return_screenshot": true}
	callTool("computer_action", observeArgs, "COMPUTER_UNSUPPORTED")
	plainAction := callTool("computer_action", map[string]any{"mount_id": mount.ID, "action": "type", "text": "你好 🌙"}, "")
	if !bytes.Contains(plainAction, []byte(`"completed":true`)) || bytes.Contains(plainAction, []byte(`"type":"image"`)) {
		t.Fatalf("plain action lost its original response: %s", plainAction)
	}
	for i := 0; i < 3; i++ {
		select {
		case request := <-requests:
			if request.ProjectID != project.ID || request.MountID != mount.ID || !request.Permissions["computer_use"] || request.Permissions["read"] || request.Permissions["execute"] {
				t.Fatalf("incorrect desktop permission snapshot: %#v", request)
			}
			if i == 2 {
				var action protocol.ComputerActionRequest
				if err := json.Unmarshal(request.Payload, &action); err != nil || action.Action != "type" || action.Text != "你好 🌙" {
					t.Fatalf("action changed in transit: %s (%v)", request.Payload, err)
				}
			}
		case <-ctx.Done():
			t.Fatal("missing desktop request")
		}
	}
	if err := s.store.UpdateMount(mount.ID, mount.Alias, mount.Description, false, false, false, false, false, false); err != nil {
		t.Fatal(err)
	}
	callTool("computer_action", map[string]any{"mount_id": mount.ID, "action": "type", "text": "revoked"}, "PERMISSION_DENIED")
	callTool("computer_action", observeArgs, "PERMISSION_DENIED")
	callTool("computer_screenshot", map[string]any{"mount_id": mount.ID}, "PERMISSION_DENIED")
	callTool("computer_screenshot", regionArgs, "PERMISSION_DENIED")
	discovery := callTool("list_computers", map[string]any{}, "")
	if bytes.Contains(discovery, []byte(mount.ID)) {
		t.Fatalf("revoked desktop remains discoverable: %s", discovery)
	}
	select {
	case request := <-requests:
		t.Fatalf("revoked desktop request reached Luna: %#v", request)
	default:
	}
	page, err := s.store.ListAuditEvents(store.AuditQuery{ProjectID: project.ID, Page: 1, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	auditJSON, err := json.Marshal(page.Items)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(auditJSON, []byte("你好 🌙")) || bytes.Contains(auditJSON, []byte(encodedImage)) {
		t.Fatalf("audit persisted desktop content: %s", auditJSON)
	}
	var successfulAction, successfulScreenshot, deniedAction bool
	for _, event := range page.Items {
		if event.Tool == "computer_action" && event.Outcome == "ok" {
			successfulAction = true
		}
		if event.Tool == "computer_screenshot" && event.Outcome == "ok" {
			successfulScreenshot = true
		}
		if event.Tool == "computer_action" && event.Outcome == "error" && event.Code != "" {
			deniedAction = true
		}
	}
	if !successfulAction || !successfulScreenshot || !deniedAction {
		t.Fatalf("missing desktop audit summaries: %s", auditJSON)
	}
}

func TestComputerImageRejectsMalformedAgentResponses(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	valid := protocol.ComputerScreenshot{Data: buf.Bytes(), MIMEType: "image/png", Width: 2, Height: 3, CoordinateSpace: "primary_display_pixels"}
	for _, test := range []struct {
		name   string
		mutate func(*protocol.ComputerScreenshot)
	}{
		{"empty", func(s *protocol.ComputerScreenshot) { s.Data = nil }},
		{"invalid_image", func(s *protocol.ComputerScreenshot) { s.Data = []byte("not an image") }},
		{"wrong_dimensions", func(s *protocol.ComputerScreenshot) { s.Width = 3 }},
		{"wrong_mime", func(s *protocol.ComputerScreenshot) { s.MIMEType = "image/jpeg" }},
		{"unknown_coordinates", func(s *protocol.ComputerScreenshot) { s.CoordinateSpace = "logical_points" }},
		{"oversized", func(s *protocol.ComputerScreenshot) { s.Data = make([]byte, protocol.MaxComputerImageBytes+1) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			shot := valid
			test.mutate(&shot)
			_, _, err := computerImageResult(shot, nil)
			if err == nil || !strings.Contains(err.Error(), "INVALID_RESPONSE") {
				t.Fatalf("invalid screenshot was not rejected: %v", err)
			}
		})
	}
}

func TestComputerImageRejectsTruncatedCapture(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	for _, mime := range []string{"image/png", "image/jpeg"} {
		t.Run(mime, func(t *testing.T) {
			var buf bytes.Buffer
			var err error
			if mime == "image/png" {
				err = png.Encode(&buf, img)
			} else {
				err = jpeg.Encode(&buf, img, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			shot := protocol.ComputerScreenshot{Data: buf.Bytes(), MIMEType: mime, Width: 2, Height: 3, CoordinateSpace: "primary_display_pixels"}
			if _, _, err := computerImageResult(shot, nil); err != nil {
				t.Fatalf("valid %s: %v", mime, err)
			}
			shot.Data = shot.Data[:len(shot.Data)-1]
			if _, _, err := image.DecodeConfig(bytes.NewReader(shot.Data)); err != nil {
				t.Fatalf("expected a valid header: %v", err)
			}
			if _, _, err := computerImageResult(shot, nil); err == nil {
				t.Fatalf("accepted truncated %s", mime)
			}
		})
	}
}

func TestComputerActionObservationMalformedImagePreservesReceipt(t *testing.T) {
	raw := json.RawMessage(`{"screenshot":{"data":"not+base64!"},"completed":true,"action":"click"}`)
	result, out, err := computerActionObservation(raw, "click")
	metadata, ok := out.(map[string]any)
	if err != nil || result != nil || !ok || metadata["completed"] != true || metadata["action"] != "click" || metadata["screenshot_error"] == nil {
		t.Fatalf("expected a confirmed click with an observation error, got result=%+v metadata=%v err=%v", result, out, err)
	}
}

func TestComputerImageMatchesRequestedRegion(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	shot := protocol.ComputerScreenshot{Data: buf.Bytes(), MIMEType: "image/png", Width: 2, Height: 3, OriginY: 8, CoordinateSpace: "primary_display_pixels"}
	want := protocol.ComputerRegion{X: 0, Y: 8, Width: 2, Height: 3}
	_, structured, err := computerImageResult(shot, &want)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(structured)
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if err := json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["origin_x"] != float64(0) || metadata["origin_y"] != float64(8) {
		t.Fatalf("region origin lost: %s", raw)
	}
	for _, other := range []protocol.ComputerRegion{
		{X: 1, Y: 8, Width: 2, Height: 3},
		{X: 0, Y: 9, Width: 2, Height: 3},
		{X: 0, Y: 8, Width: 1, Height: 3},
		{X: 0, Y: 8, Width: 2, Height: 1},
	} {
		if result, _, err := computerImageResult(shot, &other); result != nil || err == nil || !strings.Contains(err.Error(), "INVALID_RESPONSE") {
			t.Errorf("accepted a different region: requested %+v", other)
		}
	}
}

func TestComputerActionReportsCompletedWhenObservationFails(t *testing.T) {
	s, project, mount, publicURL, private := newComputerTestServer(t)
	conn := connectTestAgentWithHello(t, s, publicURL, mount.LunaID, private, protocol.Hello{
		Capabilities: []string{"computer_use", protocol.ComputerActionObserve},
	})
	defer conn.Close(websocket.StatusNormalClosure, "done")
	client := computerTestClient(t, s, project.ID, &auth.Claims{Scopes: map[string]bool{"computer.use": true}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type reply struct {
		result *mcp.CallToolResult
		err    error
	}
	done := make(chan reply, 1)
	go func() {
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "computer_action", Arguments: map[string]any{
			"mount_id": mount.ID, "action": "type", "text": "once", "return_screenshot": true,
		}})
		done <- reply{result, err}
	}()
	envelope, err := readTestEnvelope(conn, time.Second)
	if err != nil || envelope.Type != protocol.TypeRequest || envelope.Operation != protocol.ComputerActionObserve {
		t.Fatalf("expected one action with observation: %v (%v)", envelope, err)
	}
	raw := json.RawMessage(`{"ok":true,"payload":{"action":"type","completed":true,"screenshot_error":"capture unavailable"}}`)
	message, err := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: envelope.RequestID, Operation: envelope.Operation, Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, message); err != nil {
		t.Fatal(err)
	}
	out := <-done
	if out.err != nil || out.result.IsError {
		t.Fatalf("capture failure must preserve the completed action: %v (%v)", out.result, out.err)
	}
	metadata, err := json.Marshal(out.result.StructuredContent)
	if err != nil || !bytes.Contains(metadata, []byte(`"completed":true`)) || !bytes.Contains(metadata, []byte(`"screenshot_error":"capture unavailable"`)) {
		t.Fatalf("missing partial success: %s (%v)", metadata, err)
	}
	for _, content := range out.result.Content {
		if _, ok := content.(*mcp.ImageContent); ok {
			t.Fatal("missing observation returned an image")
		}
	}
}
