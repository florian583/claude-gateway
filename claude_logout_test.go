package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func forgetClaudeLogout(t *testing.T, profiles ...claudeUsageProfile) {
	t.Helper()
	t.Cleanup(func() {
		for _, p := range profiles {
			claudeLoggedOutCredentials.Delete(p.CredentialsService)
			claudeLastCredentialRead.Delete(p.CredentialsService)
		}
	})
}

func TestClaudeLogoutRecordClearsOnCredentialChange(t *testing.T) {
	profile := claudeUsageProfile{Name: "synthetic", CredentialsService: "synthetic-logout-service"}
	forgetClaudeLogout(t, profile)
	markClaudeCredentialLoggedOut(profile, "fingerprint-a")
	if !claudeLogoutCheck(profile, "fingerprint-a") || !claudeCredentialLoggedOut(profile.CredentialsService) {
		t.Fatal("unchanged credential re-enabled the account")
	}
	if claudeLogoutRecheckDue(profile.CredentialsService) {
		t.Fatal("recheck due right after a check")
	}
	if claudeLogoutCheck(profile, "fingerprint-b") || claudeCredentialLoggedOut(profile.CredentialsService) {
		t.Fatal("new login did not re-enable the account")
	}
}

func fakeSecurity(t *testing.T, bin, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestKeychainLogoutAndReloginDetection(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	profile := claudeUsageProfile{Name: "synthetic", CredentialsService: "synthetic-relogin-service"}
	forgetClaudeLogout(t, profile)
	t.Cleanup(func() { claudeOAuthCredentials.Delete(profile.CredentialsService) })
	fakeSecurity(t, bin, `printf '%s' '{"claudeAiOauth":{}}'`)
	if _, err := resolveClaudeProfileOAuthToken(context.Background(), profile); !errors.Is(err, errClaudeLoggedOut) {
		t.Fatalf("empty credential not logged out: %v", err)
	}
	future := time.Now().Add(time.Hour).UnixMilli()
	fakeSecurity(t, bin, fmt.Sprintf(`printf '%%s' '{"claudeAiOauth":{"accessToken":"sk-ant-oat-test-new","refreshToken":"synthetic-refresh","expiresAt":%d}}'`, future))
	if _, err := resolveClaudeProfileOAuthToken(context.Background(), profile); !errors.Is(err, errClaudeLoggedOut) {
		t.Fatalf("Keychain read again before the recheck interval: %v", err)
	}
	raw, _ := claudeLoggedOutCredentials.Load(profile.CredentialsService)
	record := raw.(claudeLogoutRecord)
	record.checkedAt = time.Now().Add(-2 * claudeLogoutRecheck)
	claudeLoggedOutCredentials.Store(profile.CredentialsService, record)
	if token, err := resolveClaudeProfileOAuthToken(context.Background(), profile); err != nil || token != "sk-ant-oat-test-new" || claudeCredentialLoggedOut(profile.CredentialsService) {
		t.Fatalf("new login not detected: token=%q err=%v", token, err)
	}
	missing := claudeUsageProfile{Name: "missing", CredentialsService: "synthetic-missing-service"}
	forgetClaudeLogout(t, missing)
	fakeSecurity(t, bin, "exit 44")
	if _, err := resolveClaudeProfileOAuthToken(context.Background(), missing); !errors.Is(err, errClaudeLoggedOut) {
		t.Fatalf("missing Keychain item not logged out: %v", err)
	}
	fakeSecurity(t, bin, "exit 36")
	locked := claudeUsageProfile{Name: "locked", CredentialsService: "synthetic-locked-service"}
	forgetClaudeLogout(t, locked)
	if _, err := resolveClaudeProfileOAuthToken(context.Background(), locked); err == nil || errors.Is(err, errClaudeLoggedOut) {
		t.Fatalf("locked Keychain treated as logged out: %v", err)
	}
}

func TestLoggedOutClaudeAccountIsNeverRetried(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat-test-"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	defer upstream.Close()
	cfg := compileFixture(t, testClaudeConfig(t))
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	var refreshes atomic.Int32
	s.claudeRefreshRunner = func(context.Context, claudeUsageProfile) error {
		refreshes.Add(1)
		return nil
	}
	first := cfg.ClaudeUsage.AccountProfiles["first"]
	forgetClaudeLogout(t, first)
	markClaudeCredentialLoggedOut(first, "logged-out")
	for i := 0; i < 2; i++ {
		if out := sendTestRequest(s, plainTestRequest); out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
	}
	mu.Lock()
	got := strings.Join(calls, ",")
	mu.Unlock()
	if got != "second,second" {
		t.Fatalf("logged-out account was used: calls=%q", got)
	}
	s.triggerClaudeOAuthRefresh(first)
	time.Sleep(20 * time.Millisecond)
	if refreshes.Load() != 0 {
		t.Fatal("refresh helper ran for a logged-out account")
	}
	second := cfg.ClaudeUsage.AccountProfiles["second"]
	s.markProviderBlocked("endpoint@"+second.Name, "quota_exhausted", time.Hour)
	out := sendTestRequest(s, plainTestRequest)
	mu.Lock()
	got = strings.Join(calls, ",")
	mu.Unlock()
	if out.Code != http.StatusTooManyRequests || got != "second,second" || !strings.Contains(out.Body.String(), "1x "+claudeLoggedOutSkipKind) {
		t.Fatalf("status=%d calls=%q body=%s", out.Code, got, out.Body.String())
	}
	s.clearProviderBlock("endpoint@" + second.Name)
	clearClaudeCredentialLogout(first, "test login")
	s.triggerClaudeOAuthRefresh(first)
	deadline := time.Now().Add(2 * time.Second)
	for refreshes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if refreshes.Load() != 1 {
		t.Fatal("re-enabled account did not refresh")
	}
}

func TestClaudeAccountOnHoldImmediatelyDisablesProfile(t *testing.T) {
	holdBody := `{"error":"invalid_grant","error_description":"account_on_hold","error_uri":"https://claude.ai/restricted?ref=TS-test"}`
	if !isClaudeAccountOnHoldText(holdBody) || !isClaudeAccountOnHoldText("visit https://Claude.AI/Restricted") ||
		isClaudeAccountOnHoldText(`{"error":"invalid_grant","error_description":"stale refresh token"}`) {
		t.Fatal("on-hold text detection misclassified")
	}
	var mu sync.Mutex
	var calls []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat-test-")
		mu.Lock()
		calls = append(calls, id)
		mu.Unlock()
		if id == "first" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, holdBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	defer upstream.Close()
	cfg := compileFixture(t, testClaudeConfig(t))
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	first := cfg.ClaudeUsage.AccountProfiles["first"]
	forgetClaudeLogout(t, first)
	out := sendTestRequest(s, plainTestRequest)
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
	if !claudeCredentialLoggedOut(first.CredentialsService) {
		t.Fatal("held account was not logged out on its first on-hold response")
	}
	out = sendTestRequest(s, plainTestRequest)
	mu.Lock()
	got := strings.Join(calls, ",")
	mu.Unlock()
	if out.Code != http.StatusOK || got != "first,second,second" {
		t.Fatalf("held account retried: status=%d calls=%q", out.Code, got)
	}
}

func TestClaudeTokenCountUsesAvailablePoolAccount(t *testing.T) {
	var mu sync.Mutex
	var accounts []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		accounts = append(accounts, r.URL.Path+" "+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat-test-"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"input_tokens":42}`)
	}))
	defer upstream.Close()
	cfg := compileFixture(t, testClaudeConfig(t))
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	first := cfg.ClaudeUsage.AccountProfiles["first"]
	forgetClaudeLogout(t, first)
	markClaudeCredentialLoggedOut(first, "logged-out")
	out := httptest.NewRecorder()
	s.handler().ServeHTTP(out, httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(plainTestRequest)))
	mu.Lock()
	got := strings.Join(accounts, ",")
	mu.Unlock()
	if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"input_tokens":42`) || got != "/v1/messages/count_tokens second" {
		t.Fatalf("status=%d body=%s upstream=%q", out.Code, out.Body.String(), got)
	}
}

func TestRepeatedRefreshFailureLogsAccountOut(t *testing.T) {
	s := testProxy(t, compileFixture(t, testClaudeConfig(t)))
	first := s.cfg.ClaudeUsage.AccountProfiles["first"]
	forgetClaudeLogout(t, first)
	claudeLastCredentialRead.Store(first.CredentialsService, "revoked-refresh-token")
	for i := 0; i < claudeCredentialQuarantineThreshold; i++ {
		s.noteClaudeCredentialRefreshResult(first, false)
	}
	if !claudeCredentialLoggedOut(first.CredentialsService) {
		t.Fatal("repeated refresh failure did not log the account out")
	}
	s.noteClaudeCredentialRefreshResult(first, true)
	if claudeCredentialLoggedOut(first.CredentialsService) {
		t.Fatal("successful refresh left the account logged out")
	}
}

func TestRejectedKeyResumesWhenKeyChanges(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("synthetic-old-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	var keyed, fallback atomic.Int32
	keyedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyed.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer synthetic-new-key" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"type":"authentication_error","code":"api_key_expired","message":"expired"}}`)
			return
		}
		io.WriteString(w, testMessageResponse)
	}))
	defer keyedServer.Close()
	fallbackServer := countingUpstream(t, &fallback, http.StatusOK, testMessageResponse, nil)
	f := twoProviderFixture(keyedServer.URL, fallbackServer.URL)
	prefix := "Bearer "
	p := f.Providers["endpoint"]
	p.Auth = authDefinition{Type: "command", Command: []string{"/bin/cat", keyFile}, Header: "Authorization", Prefix: &prefix}
	f.Providers["endpoint"] = p
	s := testProxy(t, compileFixture(t, f))
	t.Cleanup(func() {
		authTokenCache.Delete("endpoint")
		rejectedProviderKeys.Delete("endpoint")
	})
	for i := 0; i < 2; i++ {
		if out := sendTestRequest(s, plainTestRequest); out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
	}
	if keyed.Load() != 1 || fallback.Load() != 2 {
		t.Fatalf("rejected key retried: keyed=%d fallback=%d", keyed.Load(), fallback.Load())
	}
	if err := os.WriteFile(keyFile, []byte("synthetic-new-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := rejectedProviderKeys.Load("endpoint")
	record := raw.(rejectedProviderKey)
	record.checkedAt = time.Now().Add(-2 * rejectedKeyRecheck)
	rejectedProviderKeys.Store("endpoint", record)
	if out := sendTestRequest(s, plainTestRequest); out.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
	if keyed.Load() != 2 || fallback.Load() != 2 {
		t.Fatalf("replaced key not used: keyed=%d fallback=%d", keyed.Load(), fallback.Load())
	}
}

func TestContextOverflowMovesToLargerWindow(t *testing.T) {
	const overflowBody = `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1000500 tokens > 1000000 maximum"}}`
	for _, tc := range []struct {
		name       string
		window     int
		nextStatus int
		wantStatus int
		wantNext   int32
	}{
		{"larger_window_serves", 1048576, http.StatusOK, http.StatusOK, 1},
		{"no_larger_window", 1000000, http.StatusOK, http.StatusRequestEntityTooLarge, 0},
		{"larger_window_fails", 1048576, http.StatusTooManyRequests, http.StatusRequestEntityTooLarge, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var claude, next atomic.Int32
			small := countingUpstream(t, &claude, http.StatusBadRequest, overflowBody, nil)
			body := testMessageResponse
			if tc.nextStatus != http.StatusOK {
				body = `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
			}
			large := countingUpstream(t, &next, tc.nextStatus, body, map[string]string{"Retry-After": "5"})
			f := twoProviderFixture(small.URL, large.URL)
			m := f.Models["next"]
			m.ContextWindow = tc.window
			f.Models["next"] = m
			s := testProxy(t, compileFixture(t, f))
			out := sendTestRequest(s, plainTestRequest)
			if out.Code != tc.wantStatus || claude.Load() != 1 || next.Load() != tc.wantNext {
				t.Fatalf("status=%d calls=%d/%d body=%s", out.Code, claude.Load(), next.Load(), out.Body.String())
			}
			if tc.wantStatus == http.StatusRequestEntityTooLarge && !strings.Contains(out.Body.String(), "prompt is too long") {
				t.Fatalf("overflow detail lost: %s", out.Body.String())
			}
		})
	}
}

func TestLoggedOutAccountReportsAuthBlockedInRoutingAndUsageRefresh(t *testing.T) {
	cfg := compileFixture(t, testClaudeConfig(t))
	s := testProxy(t, cfg)
	first := cfg.ClaudeUsage.AccountProfiles["first"]
	forgetClaudeLogout(t, first)
	markClaudeCredentialLoggedOut(first, "logged-out")

	s.refreshClaudeUsageProfiles(context.Background(), true)
	if blocked, state := s.providerBlocked(cfg.ClaudeUsage.Provider + "@" + first.Name); !blocked || state.Reason != claudeLoggedOutReason {
		t.Fatalf("refreshClaudeUsageProfiles did not record auth_logged_out block: blocked=%v state=%+v", blocked, state)
	}

	status := s.configuredClaudeUsageStatus()
	profiles := status["profiles"].(map[string]any)
	entry := profiles[first.Name].(map[string]any)
	models := entry["models"].(map[string]any)
	for name, raw := range models {
		m := raw.(map[string]any)
		if m["eligible"] != false || m["blockReason"] != claudeLoggedOutReason {
			t.Fatalf("model %s routing status=%+v, want eligible=false blockReason=%q", name, m, claudeLoggedOutReason)
		}
	}
}
