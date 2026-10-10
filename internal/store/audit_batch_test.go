package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRecordAuditEventsContextPreservesMixedRecords(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	records := []AuditRecord{
		{
			ProjectID: "project-a", MountID: "mount-a", Tool: "read_file", Method: "tools/call",
			Category: "business", Outcome: "ok", Code: "business-code", Duration: 123 * time.Millisecond,
			InputBytes: 17, OutputBytes: 73, InputSHA256: "input-hash-a", OutputSHA256: "output-hash-a",
			RequestID: "business-request", Endpoint: "/mcp/project-a", ClientIDHash: "client-a",
			HTTPStatus: 200, DiagnosticCode: "business-diagnostic", AuditQueueDelayMS: 14,
		},
		{
			ProjectID: "project-b", Method: "initialize", Category: "handshake", Outcome: "error",
			Code: "handshake-code", Duration: 27 * time.Millisecond, InputBytes: 31, OutputBytes: 42,
			InputSHA256: "input-hash-b", OutputSHA256: "output-hash-b", RequestID: "handshake-request",
			Endpoint: "/mcp/project-b", ClientIDHash: "client-b", HTTPStatus: 503,
			DiagnosticCode: "database_timeout", AuditQueueDelayMS: 29,
		},
		{
			Method: "POST", Category: "oauth", Outcome: "ok", Duration: 8 * time.Millisecond,
			InputBytes: 109, OutputBytes: 211, RequestID: "oauth-request", Endpoint: "/oauth/token",
			GrantType: "refresh_token", ClientIDHash: "client-c", HTTPStatus: 200,
			DiagnosticCode: "refresh_replay_grace", AuditQueueDelayMS: 35,
		},
	}
	before := time.Now().UTC()
	if err := s.RecordAuditEventsContext(context.Background(), records); err != nil {
		t.Fatal(err)
	}
	after := time.Now().UTC()
	page, err := s.ListAuditEvents(AuditQuery{PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != len(records) || len(page.Items) != len(records) {
		t.Fatalf("batch did not persist every record: total=%d items=%d", page.Total, len(page.Items))
	}
	wantByRequest := make(map[string]AuditRecord, len(records))
	for _, record := range records {
		wantByRequest[record.RequestID] = record
	}
	ids := make(map[string]bool, len(records))
	for _, event := range page.Items {
		if event.ID == "" || ids[event.ID] {
			t.Errorf("batch event must have a unique ID: %q", event.ID)
		}
		ids[event.ID] = true
		if event.CreatedAt.Before(before) || event.CreatedAt.After(after) {
			t.Errorf("event timestamp is outside the batch write: %s", event.CreatedAt)
		}
		got := AuditRecord{
			ProjectID: event.ProjectID, MountID: event.MountID, Tool: event.Tool, Method: event.Method,
			Category: event.Category, Outcome: event.Outcome, Code: event.Code,
			Duration:   time.Duration(event.DurationMS) * time.Millisecond,
			InputBytes: event.InputBytes, OutputBytes: event.OutputBytes,
			InputSHA256: event.InputSHA256, OutputSHA256: event.OutputSHA256,
			RequestID: event.RequestID, Endpoint: event.Endpoint, GrantType: event.GrantType,
			ClientIDHash: event.ClientIDHash, HTTPStatus: event.HTTPStatus,
			DiagnosticCode: event.DiagnosticCode, AuditQueueDelayMS: event.AuditQueueDelayMS,
		}
		want, ok := wantByRequest[event.RequestID]
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("batch metadata changed for %q:\n got: %#v\nwant: %#v", event.RequestID, got, want)
		}
	}
}

func TestRecordAuditEventsContextCancelsConnectionWait(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, err := s.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	records := []AuditRecord{{RequestID: "canceled", Category: "business", Outcome: "ok"}}
	done := make(chan error, 1)
	go func() { done <- s.RecordAuditEventsContext(ctx, records) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("batch should cancel while waiting for the occupied connection: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("batch ignored its context while waiting for the occupied connection")
	}
	if err := s.RecordAuditEventsContext(context.Background(), nil); err != nil {
		t.Fatalf("empty batch should not need a database connection: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListAuditEvents(AuditQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 0 {
		t.Fatalf("canceled batch persisted %d records", page.Total)
	}
	if err := s.RecordAuditEventsContext(context.Background(), records); err != nil {
		t.Fatalf("batch did not recover after the connection was released: %v", err)
	}
}

func TestRecordAuditEventsContextRollsBackEntireBatch(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RecordMCPEvent(AuditRecord{RequestID: "existing", Category: "business", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_audit_batch BEFORE INSERT ON audit_events
WHEN NEW.request_id='fail'
BEGIN SELECT RAISE(ABORT, 'injected audit write failure'); END`); err != nil {
		t.Fatal(err)
	}
	records := []AuditRecord{
		{RequestID: "first", Category: "handshake", Outcome: "ok"},
		{RequestID: "fail", Category: "oauth", Outcome: "error"},
		{RequestID: "last", Category: "business", Outcome: "ok"},
	}
	if err := s.RecordAuditEventsContext(context.Background(), records); err == nil || !strings.Contains(err.Error(), "injected audit write failure") {
		t.Fatalf("batch did not report the injected write failure: %v", err)
	}
	page, err := s.ListAuditEvents(AuditQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].RequestID != "existing" {
		t.Fatalf("failed batch left partial records or changed prior records: %#v", page)
	}
	if _, err := s.DB().Exec(`DROP TRIGGER fail_audit_batch`); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAuditEventsContext(context.Background(), records); err != nil {
		t.Fatalf("batch did not recover after the failed transaction: %v", err)
	}
	page, err = s.ListAuditEvents(AuditQuery{})
	if err != nil || page.Total != 4 {
		t.Fatalf("successful retry did not persist the complete batch: total=%d error=%v", page.Total, err)
	}
}
