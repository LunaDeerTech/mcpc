package luna

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadUsesRuntimeVersionInsteadOfStoredVersion(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(Config{
		LunaID:     "luna-1",
		Name:       "Desk",
		TerraURL:   "https://terra.example",
		PrivateKey: "legacy-key",
		Version:    "0.2.6",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	client, err := Load(configPath, "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	if client.Version != "0.3.0" {
		t.Fatalf("runtime version mismatch: got %q want %q", client.Version, "0.3.0")
	}
	if client.Config.Version != "0.2.6" {
		t.Fatalf("legacy config version should remain readable, got %q", client.Config.Version)
	}
}

func TestEnrollReportsAndPersistsRuntimeVersion(t *testing.T) {
	var reportedVersion string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/enroll" {
			http.NotFound(w, r)
			return
		}
		var payload struct {
			Version string `json:"version"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode enrollment: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		reportedVersion = payload.Version
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"luna_id":       "luna-1",
			"name":          "Desk",
			"terra_url":     server.URL,
			"terra_version": "9.9.9",
		})
	}))
	defer server.Close()

	configPath := filepath.Join(t.TempDir(), "config.json")
	client, err := Enroll(context.Background(), server.URL, "token", configPath, "0.3.0")
	if err != nil {
		t.Fatal(err)
	}
	if reportedVersion != "0.3.0" {
		t.Fatalf("enrollment reported version %q, want %q", reportedVersion, "0.3.0")
	}
	if client.Version != "0.3.0" || client.Config.Version != "0.3.0" {
		t.Fatalf("runtime version was not retained: runtime=%q config=%q", client.Version, client.Config.Version)
	}

	saved, err := Load(configPath, "0.3.1")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != "0.3.1" || saved.Config.Version != "0.3.0" {
		t.Fatalf("upgrade should use binary version without rewriting legacy config: runtime=%q config=%q", saved.Version, saved.Config.Version)
	}
}

func TestChallengeClassifiesAuthenticationFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"challenge_denied"}`, http.StatusUnauthorized)
	}))
	defer server.Close()

	client := &Client{Config: Config{TerraURL: server.URL, LunaID: "luna-1"}}
	_, err := client.challenge(context.Background())
	var connectErr *connectError
	if !errors.As(err, &connectErr) || !connectErr.auth {
		t.Fatalf("expected authentication error classification, got %v", err)
	}
}

func TestRetryTimingHelpers(t *testing.T) {
	if got := parseRetryAfter("7"); got != 7*time.Second {
		t.Fatalf("Retry-After seconds mismatch: %v", got)
	}
	for i := 0; i < 100; i++ {
		got := jitter(10 * time.Second)
		if got < 8*time.Second || got > 12*time.Second {
			t.Fatalf("jitter out of expected range: %v", got)
		}
	}
}
