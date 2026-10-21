package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/store"
)

func newSettingsService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	service, err := New(db, "https://terra.example", "password")
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestSharedOAuthAllowlistMatching(t *testing.T) {
	defaults := store.DefaultOAuthSettings().AllowedHosts
	for _, raw := range []string{
		"https://chatgpt.com", "https://sub.chatgpt.com", "https://chat.openai.com", "https://sub.chat.openai.com",
		"http://localhost:8765", "https://localhost:8765", "http://127.0.0.1:8765", "http://[::1]:8765",
		"https://CHATGPT.com:8443",
	} {
		if !redirectAllowed(raw+"/callback?state=example", defaults) || !CORSOriginAllowed(raw, defaults) {
			t.Errorf("default host should allow callback and browser origin %q", raw)
		}
	}
	for _, raw := range []string{
		"https://client.example", "https://chatgpt.com.evil.example", "https://evilchatgpt.com",
		"http://chatgpt.com", "http://sub.localhost", "http://127.0.0.2", "ftp://localhost",
		"https://user@chatgpt.com", "https://chatgpt.com:70000", "https://chatgpt.com:",
		"https://chatgpt.com#", "https://chatgpt.com#fragment", "https://*.chatgpt.com",
	} {
		if redirectAllowed(raw, defaults) || CORSOriginAllowed(raw, defaults) {
			t.Errorf("unexpected allowed URL %q", raw)
		}
	}
	for _, raw := range []string{"https://chatgpt.com/", "https://chatgpt.com/path", "https://chatgpt.com?query", "https://chatgpt.com?"} {
		if !redirectAllowed(raw, defaults) || CORSOriginAllowed(raw, defaults) {
			t.Errorf("callback syntax must not also be accepted as a browser origin: %q", raw)
		}
	}
	wildcard := []string{"*.client.example"}
	for _, raw := range []string{"https://app.client.example", "https://nested.app.client.example:8080"} {
		if !redirectAllowed(raw, wildcard) || !CORSOriginAllowed(raw, wildcard) {
			t.Errorf("subdomain did not match wildcard: %q", raw)
		}
	}
	for _, raw := range []string{"https://client.example", "https://otherclient.example", "https://client.example.attacker.test"} {
		if redirectAllowed(raw, wildcard) || CORSOriginAllowed(raw, wildcard) {
			t.Errorf("wildcard crossed host boundary: %q", raw)
		}
	}
	if redirectAllowed("https://chatgpt.com", nil) || CORSOriginAllowed("https://chatgpt.com", nil) {
		t.Fatal("empty allowlist must deny all hosts")
	}
}

func TestOAuthSettingsValidationAndSnapshot(t *testing.T) {
	service := newSettingsService(t)
	ctx := context.Background()
	input := store.OAuthSettings{AllowedHosts: []string{" CLIENT.Example ", "*.CLIENT.example", "client.example", "::1"}}
	want := store.OAuthSettings{AllowedHosts: []string{"client.example", "*.client.example", "::1"}}
	saved, err := service.UpdateOAuthSettings(ctx, input)
	if err != nil || !reflect.DeepEqual(saved, want) {
		t.Fatalf("normalized settings = %#v, err = %v", saved, err)
	}
	input.AllowedHosts[0] = "mutated-input.example"
	saved.AllowedHosts[0] = "mutated-response.example"
	snapshot, err := service.OAuthSettings(ctx)
	if err != nil || !reflect.DeepEqual(snapshot, want) {
		t.Fatalf("snapshot aliased update input/response: %#v, %v", snapshot, err)
	}
	snapshot.AllowedHosts[0] = "mutated-snapshot.example"
	for _, bad := range []string{
		"", "*", "*.com", "example.*", "*example.com", "*.127.0.0.1", "https://client.example",
		"client.example/path", "client.example:443", "client.example?query", "client.example#fragment",
		"user@client.example", "client..example", "client.example.", "-client.example", "client-.example",
		"[::1]", "fe80::1%eth0", "client example", "client_example", strings.Repeat("a", 64) + ".example",
	} {
		if _, err := service.UpdateOAuthSettings(ctx, store.OAuthSettings{AllowedHosts: []string{bad}}); !errors.Is(err, ErrInvalidOAuthSettings) {
			t.Errorf("invalid host %q was accepted: %v", bad, err)
		}
	}
	tooMany := make([]string, maxOAuthAllowlistEntries+1)
	for i := range tooMany {
		tooMany[i] = "client.example"
	}
	if _, err := service.UpdateOAuthSettings(ctx, store.OAuthSettings{AllowedHosts: tooMany}); !errors.Is(err, ErrInvalidOAuthSettings) {
		t.Fatalf("oversized allowlist was accepted: %v", err)
	}
	snapshot, err = service.OAuthSettings(ctx)
	if err != nil || !reflect.DeepEqual(snapshot, want) {
		t.Fatalf("invalid saves changed snapshot: %#v, %v", snapshot, err)
	}
	persisted, err := service.Store.GetOAuthSettings(ctx)
	if err != nil || !reflect.DeepEqual(persisted, want) {
		t.Fatalf("invalid saves changed persisted settings: %#v, %v", persisted, err)
	}
	if _, err := service.UpdateOAuthSettings(ctx, store.OAuthSettings{}); err != nil {
		t.Fatal(err)
	}
	empty, err := service.OAuthSettings(ctx)
	if err != nil || empty.AllowedHosts == nil || len(empty.AllowedHosts) != 0 {
		t.Fatalf("empty policy should remain an empty JSON array: %#v, %v", empty, err)
	}
}

func TestOAuthSettingsApplyToRegisteredCachedAndPreRegisteredClients(t *testing.T) {
	service := newSettingsService(t)
	ctx := context.Background()
	newCallback := "https://client.example/callback"
	localCallback := "http://localhost:8765/callback"
	register := func() *httptest.ResponseRecorder {
		payload, err := json.Marshal(map[string]any{"redirect_uris": []string{newCallback, localCallback}})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(string(payload)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		service.RegisterClient(response, request)
		return response
	}
	if response := register(); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_client_metadata") {
		t.Fatalf("non-default callback should fail registration: %d %s", response.Code, response.Body.String())
	}
	settings := store.DefaultOAuthSettings()
	settings.AllowedHosts = append(settings.AllowedHosts, "client.example")
	if _, err := service.UpdateOAuthSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	response := register()
	var registered clientMetadata
	if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &registered) != nil {
		t.Fatalf("added callback should register: %d %s", response.Code, response.Body.String())
	}
	if !service.validClientRedirect(registered.ClientID, newCallback) || !service.validClientRedirect(registered.ClientID, localCallback) {
		t.Fatal("registered callbacks were not allowed after save")
	}
	cimdID := "https://metadata.example/client.json"
	fetches := 0
	service.cimdFetch = func(context.Context, string) (cimdFetchResult, error) {
		fetches++
		return cimdFetchResult{metadata: clientMetadata{
			ClientID: cimdID, RedirectURIs: []string{newCallback, localCallback},
		}, ttl: time.Minute}, nil
	}
	if !service.validClientRedirect(cimdID, newCallback) || !service.validClientRedirect(cimdID, localCallback) || fetches != 1 {
		t.Fatalf("CIMD callbacks/cache did not work before policy update; fetches=%d", fetches)
	}
	if !service.validClientRedirect(chatGPTClientID, chatGPTRedirectURI) {
		t.Fatal("default ChatGPT callback should be allowed")
	}
	if _, err := service.UpdateOAuthSettings(ctx, store.OAuthSettings{AllowedHosts: []string{"localhost"}}); err != nil {
		t.Fatal(err)
	}
	for _, clientID := range []string{registered.ClientID, cimdID} {
		if service.validClientRedirect(clientID, newCallback) {
			t.Errorf("client %s bypassed updated callback allowlist", clientID)
		}
		if !service.validClientRedirect(clientID, localCallback) {
			t.Errorf("client %s lost remaining allowed callback when another domain was removed", clientID)
		}
	}
	if fetches != 1 {
		t.Fatalf("CIMD policy update should work with existing metadata cache; fetches=%d", fetches)
	}
	if service.validClientRedirect(chatGPTClientID, chatGPTRedirectURI) {
		t.Fatal("pre-registered ChatGPT bypassed updated callback allowlist")
	}
	if _, err := service.UpdateOAuthSettings(ctx, store.OAuthSettings{}); err != nil {
		t.Fatal(err)
	}
	if service.validClientRedirect(registered.ClientID, localCallback) {
		t.Fatal("empty policy should block previously registered local callbacks")
	}
}

func TestOAuthSettingsFailedSaveKeepsPublishedSnapshot(t *testing.T) {
	service := newSettingsService(t)
	ctx := context.Background()
	before, err := service.OAuthSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateOAuthSettings(ctx, store.OAuthSettings{}); err == nil {
		t.Fatal("save to closed database should fail")
	}
	after, err := service.OAuthSettings(ctx)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("failed persistence published a new policy: %#v, %v", after, err)
	}
}

func TestOAuthSettingsConcurrentSavesMatchPersistedPolicy(t *testing.T) {
	service := newSettingsService(t)
	ctx := context.Background()
	var workers sync.WaitGroup
	for _, host := range []string{"first.example", "second.example", "third.example", "fourth.example"} {
		workers.Go(func() {
			if _, err := service.UpdateOAuthSettings(ctx, store.OAuthSettings{AllowedHosts: []string{host}}); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	persisted, err := service.Store.GetOAuthSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.OAuthSettings(ctx)
	if err != nil || !reflect.DeepEqual(snapshot, persisted) {
		t.Fatalf("concurrent writes published a stale policy: snapshot=%#v persisted=%#v err=%v", snapshot, persisted, err)
	}
	restarted, err := New(service.Store, service.PublicURL, service.AdminSecret)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := restarted.OAuthSettings(ctx)
	if err != nil || !reflect.DeepEqual(reloaded, persisted) {
		t.Fatalf("new service did not load persisted policy: %#v, %v", reloaded, err)
	}
}
