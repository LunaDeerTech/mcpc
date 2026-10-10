package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/store"
)

func TestBearerDatabaseFailurePreservesCauseAndRecovers(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "bearer.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "http://localhost", "test")
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject("bearer")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := svc.IssueMCPToken(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp/"+project.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resource := svc.ProjectResource(project.ID)
	conn, err := db.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = svc.AuthenticateBearerContext(ctx, req, resource, "")
	if !errors.Is(err, ErrBearerDatabaseUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a database error preserving timeout, got %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AuthenticateBearerContext(context.Background(), req, resource, ""); err != nil {
		t.Fatalf("token no longer authenticates after database recovery: %v", err)
	}
	req.Header.Set("Authorization", "Bearer invalid-token")
	if _, err := svc.AuthenticateBearerContext(context.Background(), req, resource, ""); err == nil || errors.Is(err, ErrBearerDatabaseUnavailable) {
		t.Fatalf("invalid token should be an authentication failure, got %v", err)
	}
}
