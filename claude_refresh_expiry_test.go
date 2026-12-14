package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func syntheticOAuthFixture(accessToken string, expiresAt, refreshExpiresAt int64) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"synthetic-refresh-token","expiresAt":%d,"refreshTokenExpiresAt":%d}}`,
		accessToken, expiresAt, refreshExpiresAt)
}

func resolveSyntheticProfile(t *testing.T, profile claudeUsageProfile) {
	t.Helper()
	forgetClaudeLogout(t, profile)
	t.Cleanup(func() { claudeOAuthCredentials.Delete(profile.CredentialsService) })
	if _, err := resolveClaudeProfileOAuthToken(context.Background(), profile); err != nil {
		t.Fatalf("resolve synthetic profile: %v", err)
	}
}

func TestRefreshExpiryParsedFromMillisecondsCredential(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	profile := claudeUsageProfile{Name: "expiring", CredentialsService: "synthetic-expiring-service"}
	refreshAt := time.Now().Add(30 * time.Hour)
	fakeSecurity(t, bin, fmt.Sprintf("printf '%%s' '%s'",
		syntheticOAuthFixture("sk-ant-oat-test-expiring", 4102444800000, refreshAt.UnixMilli())))
	resolveSyntheticProfile(t, profile)
	expiresAt, hoursLeft, soon, known := claudeProfileRefreshExpiry(profile.CredentialsService, time.Now())
	if !known {
		t.Fatal("refresh expiry must be known after a credential read")
	}
	if !soon {
		t.Fatal("30h remaining must be inside the 72h expiring-soon window")
	}
	if hoursLeft < 29.9 || hoursLeft > 30.1 {
		t.Fatalf("hoursLeft = %v, want ~30.0", hoursLeft)
	}
	if expiresAt.Unix() != refreshAt.Truncate(time.Second).Unix() {
		t.Fatalf("expiresAt = %v, want %v", expiresAt, refreshAt)
	}
}

func TestRefreshExpiryParsedFromSecondsCredential(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	profile := claudeUsageProfile{Name: "distant", CredentialsService: "synthetic-distant-service"}
	refreshAt := time.Now().Add(20 * 24 * time.Hour)
	fakeSecurity(t, bin, fmt.Sprintf("printf '%%s' '%s'",
		syntheticOAuthFixture("sk-ant-oat-test-distant", 4102444800000, refreshAt.Unix())))
	resolveSyntheticProfile(t, profile)
	_, _, soon, known := claudeProfileRefreshExpiry(profile.CredentialsService, time.Now())
	if !known {
		t.Fatal("refresh expiry must be known after a credential read")
	}
	if soon {
		t.Fatal("20 days remaining must not be inside the 72h expiring-soon window")
	}
}

func TestRefreshExpiryUnknownWithoutFieldOrCache(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	profile := claudeUsageProfile{Name: "legacy", CredentialsService: "synthetic-legacy-service"}
	fakeSecurity(t, bin, `printf '%s' '{"claudeAiOauth":{"accessToken":"sk-ant-oat-test-legacy","refreshToken":"synthetic","expiresAt":4102444800000}}'`)
	resolveSyntheticProfile(t, profile)
	if _, _, _, known := claudeProfileRefreshExpiry(profile.CredentialsService, time.Now()); known {
		t.Fatal("credential without refreshTokenExpiresAt must report unknown")
	}
	if _, _, _, known := claudeProfileRefreshExpiry("synthetic-never-read-service", time.Now()); known {
		t.Fatal("uncached service must report unknown")
	}
	if _, _, _, known := claudeProfileRefreshExpiry("", time.Now()); known {
		t.Fatal("empty service must report unknown")
	}
}

func TestRoutingAndStatusExposeRefreshExpiryWithoutKeychain(t *testing.T) {
	f := testClaudeConfig(t)
	cfg := compileFixture(t, f)
	s := testProxy(t, cfg)
	profiles := cfg.ClaudeUsage.AccountProfiles
	if len(profiles) == 0 {
		t.Fatal("fixture has no account profiles")
	}
	first := profiles["first"]
	expiring := time.Now().Add(30 * time.Hour)
	claudeOAuthCredentials.Store(first.CredentialsService, cachedClaudeOAuthCredential{
		token: "sk-ant-oat-test-first", fetchedAt: time.Now(),
		expiresAt: time.Now().Add(time.Hour), refreshExpiresAt: expiring})
	t.Cleanup(func() { claudeOAuthCredentials.Delete(first.CredentialsService) })
	second := profiles["second"]
	claudeOAuthCredentials.Store(second.CredentialsService, cachedClaudeOAuthCredential{
		token: "sk-ant-oat-test-second", fetchedAt: time.Now(),
		expiresAt: time.Now().Add(time.Hour), refreshExpiresAt: time.Now().Add(20 * 24 * time.Hour)})
	t.Cleanup(func() { claudeOAuthCredentials.Delete(second.CredentialsService) })

	// A sentinel `security` script proves /routing and /status never touch the Keychain.
	bin := t.TempDir()
	marker := filepath.Join(bin, "security-called")
	if err := os.WriteFile(filepath.Join(bin, "security"),
		[]byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	routing := httptest.NewRecorder()
	s.handler().ServeHTTP(routing, httptest.NewRequest(http.MethodGet, "/routing", nil))
	if routing.Code != http.StatusOK {
		t.Fatalf("/routing = %d", routing.Code)
	}
	var routed struct {
		ClaudeUsage struct {
			Profiles map[string]map[string]any `json:"profiles"`
		} `json:"claudeUsage"`
	}
	if err := json.Unmarshal(routing.Body.Bytes(), &routed); err != nil {
		t.Fatal(err)
	}
	entry := routed.ClaudeUsage.Profiles["first"]
	if entry == nil {
		t.Fatal("/routing missing first profile")
	}
	if entry["refreshTokenExpiringSoon"] != true {
		t.Fatalf("first profile expiringSoon = %v, want true", entry["refreshTokenExpiringSoon"])
	}
	hours, ok := entry["refreshTokenExpiresInHours"].(float64)
	if !ok || hours < 29.9 || hours > 30.1 {
		t.Fatalf("first profile expiresInHours = %v, want ~30.0", hours)
	}
	if entry["refreshTokenExpiresAt"] != expiring.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z") {
		t.Fatalf("first profile expiresAt = %v", entry["refreshTokenExpiresAt"])
	}
	secondEntry := routed.ClaudeUsage.Profiles["second"]
	if secondEntry["refreshTokenExpiringSoon"] != false {
		t.Fatalf("second profile expiringSoon = %v, want false", secondEntry["refreshTokenExpiringSoon"])
	}

	status := httptest.NewRecorder()
	s.handler().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/status", nil))
	if status.Code != http.StatusOK {
		t.Fatalf("/status = %d", status.Code)
	}
	var body struct {
		Expiring []string `json:"expiringRefreshProfiles"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Expiring) != 1 || body.Expiring[0] != "first" {
		t.Fatalf("expiringRefreshProfiles = %v, want [first]", body.Expiring)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("/routing or /status invoked Keychain; both must read only the in-memory cache")
	}
}
