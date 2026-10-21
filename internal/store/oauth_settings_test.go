package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func TestOAuthSettingsDefaultAndSavedPoliciesSurviveReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "settings.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	got, err := s.GetOAuthSettings(ctx)
	if err != nil || !reflect.DeepEqual(got, DefaultOAuthSettings()) {
		t.Fatalf("initial OAuth settings: %+v, %v", got, err)
	}
	for _, want := range []OAuthSettings{
		{AllowedHosts: []string{"client.example", "*.client.example"}},
		{AllowedHosts: []string{}},
	} {
		if err := s.SetOAuthSettings(ctx, want); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		got, err = s.GetOAuthSettings(ctx)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("saved OAuth settings after restart: got %+v, want %+v, err %v", got, want, err)
		}
	}
}

func TestOAuthSettingsMigrationKeepsExistingData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at TEXT NOT NULL);
		INSERT INTO projects(id,name,created_at) VALUES('legacy-project','Legacy project','2026-01-01T00:00:00Z');`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetOAuthSettings(context.Background())
	if err != nil || !reflect.DeepEqual(got, DefaultOAuthSettings()) {
		t.Fatalf("migrated default OAuth settings: %+v, %v", got, err)
	}
	project, err := s.GetProject("legacy-project")
	if err != nil || project.Name != "Legacy project" {
		t.Fatalf("migration changed existing project: %+v, %v", project, err)
	}
	var markers int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version=12`).Scan(&markers); err != nil || markers != 1 {
		t.Fatalf("OAuth settings migration marker: %d, %v", markers, err)
	}
}

func TestOAuthSettingsNormalizesNilLists(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.SetOAuthSettings(ctx, OAuthSettings{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetOAuthSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil || string(raw) != `{"allowed_hosts":[]}` {
		t.Fatalf("empty allowlists should be arrays: %s, %v", raw, err)
	}
}
