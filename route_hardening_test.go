package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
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

const plainTestRequest = `{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`

func countingUpstream(t *testing.T, calls *atomic.Int32, status int, body string, headers map[string]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		for key, value := range headers {
			w.Header().Set(key, value)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func twoProviderFixture(firstURL, secondURL string) fileConfig {
	f := testConfig(firstURL, "anthropic")
	f.Providers["second"] = providerDefinition{Protocol: "anthropic", BaseURL: secondURL, Billing: "local", Auth: authDefinition{Type: "none"}}
	m := f.Models["model"]
	m.Provider = "second"
	f.Models["next"] = m
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "next"}}}
	return f
}

func TestRejectedProviderKeyIsSkipped(t *testing.T) {
	var rejected, served atomic.Int32
	bad := countingUpstream(t, &rejected, http.StatusUnauthorized, `{"error":{"type":"authentication_error","code":"api_key_expired","message":"This API key has expired."}}`, nil)
	good := countingUpstream(t, &served, http.StatusOK, testMessageResponse, nil)
	s := testProxy(t, compileFixture(t, twoProviderFixture(bad.URL, good.URL)))
	for i := 0; i < 3; i++ {
		if out := sendTestRequest(s, plainTestRequest); out.Code != http.StatusOK {
			t.Fatalf("request %d status=%d body=%s", i, out.Code, out.Body.String())
		}
	}
	if rejected.Load() != 1 || served.Load() != 3 {
		t.Fatalf("rejected key retried: rejected=%d served=%d", rejected.Load(), served.Load())
	}
	if blocked, state := s.providerBlocked("endpoint"); !blocked || state.Reason != providerCredentialRejectedReason {
		t.Fatalf("provider not blocked: blocked=%v state=%+v", blocked, state)
	}
}

func TestBrowserOriginRejectedAndUpstreamCORSStripped(t *testing.T) {
	var calls atomic.Int32
	upstream := countingUpstream(t, &calls, http.StatusOK, testMessageResponse, map[string]string{"Access-Control-Allow-Origin": "*", "Access-Control-Allow-Methods": "POST"})
	s := testProxy(t, compileFixture(t, testConfig(upstream.URL, "anthropic")))
	out := sendTestRequest(s, plainTestRequest)
	if out.Code != http.StatusOK || out.Header().Get("Access-Control-Allow-Origin") != "" || out.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("status=%d headers=%v", out.Code, out.Header())
	}
	request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(plainTestRequest))
	request.Header.Set("Origin", "https://site.example")
	request.Header.Set("Content-Type", "text/plain")
	browser := httptest.NewRecorder()
	s.handler().ServeHTTP(browser, request)
	if browser.Code != http.StatusForbidden || calls.Load() != 1 {
		t.Fatalf("browser request status=%d upstream calls=%d", browser.Code, calls.Load())
	}
}

func TestExhaustedChainExplainsSkippedRoutes(t *testing.T) {
	var calls atomic.Int32
	upstream := countingUpstream(t, &calls, http.StatusOK, testMessageResponse, nil)
	s := testProxy(t, compileFixture(t, twoProviderFixture(upstream.URL, upstream.URL)))
	s.markProviderBlocked("endpoint", "quota_exhausted", time.Hour)
	s.markProviderBlocked("second", "quota_exhausted", 2*time.Hour)
	out := sendTestRequest(s, plainTestRequest)
	var body struct {
		Error struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if out.Code != http.StatusTooManyRequests || calls.Load() != 0 {
		t.Fatalf("status=%d calls=%d body=%s", out.Code, calls.Load(), out.Body.String())
	}
	if !strings.Contains(body.Error.Message, "2x provider_limited") || !strings.Contains(body.Error.Message, "earliest route recovery in 1h0m") {
		t.Fatalf("message lacks route summary: %q", body.Error.Message)
	}
	if retry := out.Header().Get("Retry-After"); retry != "60" {
		t.Fatalf("Retry-After=%q, want the 60s client bound", retry)
	}
}

func TestClaudeAccountSkipsShareOneMetricsRow(t *testing.T) {
	var calls atomic.Int32
	upstream := countingUpstream(t, &calls, http.StatusOK, testMessageResponse, nil)
	f := testClaudeConfig(t)
	f.Providers["glm"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, Billing: "local", Auth: authDefinition{Type: "none"}}
	m := f.Models["model"]
	m.Provider, m.Upstream = "glm", "zai/glm-5.3-flash"
	f.Models["glm"] = m
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "glm"}}}
	cfg := compileFixture(t, f)
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	for _, profile := range cfg.ClaudeUsage.AccountProfiles {
		s.markProviderBlocked("endpoint@"+profile.Name, "quota_exhausted", time.Hour)
	}
	if out := sendTestRequest(s, plainTestRequest); out.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("status=%d calls=%d body=%s", out.Code, calls.Load(), out.Body.String())
	}
	var skips []metricsSample
	for _, sample := range s.metrics.read(0) {
		if sample.RecordKind == "skip" && sample.Provider == "endpoint" {
			skips = append(skips, sample)
		}
	}
	if len(skips) != 1 || skips[0].SkipCount != 2 || skips[0].ClaudeProfile != "" || skips[0].recordCount() != 2 {
		t.Fatalf("skips=%+v", skips)
	}
	policySkips := 0
	for _, group := range summarizeMetrics(s.metrics.read(0), 0).Groups {
		policySkips += group.PolicySkips
	}
	if policySkips != 2 {
		t.Fatalf("policy skips=%d, want 2", policySkips)
	}
}

func TestCredentialRetryDelayBacksOff(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 7: time.Hour, 100: time.Hour} {
		if got := credentialRetryDelay(failures); got != want {
			t.Fatalf("failures=%d delay=%s want=%s", failures, got, want)
		}
	}
}

func TestMorphAllowanceRestsRoute(t *testing.T) {
	f := testConfig("http://127.0.0.1:1", "anthropic")
	p := f.Providers["endpoint"]
	p.Variant = "morph-ultra"
	f.Providers["endpoint"] = p
	s := testProxy(t, compileFixture(t, f))
	header := func(remaining string) http.Header {
		return http.Header{"X-Morph-Ultra-Uncached-Input-Remaining": {remaining}, "X-Morph-Ultra-Uncached-Input-Limit": {"24290"}, "X-Morph-Ultra-Uncached-Input-Burst-Remaining": {"0"}}
	}
	plenty := modelConfig{Provider: "endpoint", Upstream: "plenty"}
	s.observeMorphAllowance("endpoint", "endpoint", plenty, header("20000"))
	if blocked, _ := s.providerBlockForCandidate("endpoint", plenty); blocked {
		t.Fatal("route rested with allowance left")
	}
	spent := modelConfig{Provider: "endpoint", Upstream: "spent"}
	s.observeMorphAllowance("endpoint", "endpoint", spent, header("100"))
	blocked, state := s.providerBlockForCandidate("endpoint", spent)
	if !blocked || state.Reason != temporaryRateLimitReason || time.Until(state.BlockedUntil) > time.Minute {
		t.Fatalf("spent allowance not rested: blocked=%v state=%+v", blocked, state)
	}
	p.Variant = "generic"
	f.Providers["endpoint"] = p
	other := testProxy(t, compileFixture(t, f))
	other.observeMorphAllowance("endpoint", "endpoint", spent, header("0"))
	if blocked, _ := other.providerBlockForCandidate("endpoint", spent); blocked {
		t.Fatal("non-Morph provider rested")
	}
}

func TestClaudePoolRetentionHoldsFallbackWhileQuotaHeadroom(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fiveHour   float64
		wantFlash  int32
		wantStatus int
	}{
		{"headroom holds the cascade", 10, 0, http.StatusTooManyRequests},
		{"exhaustion releases the cascade", 100, 1, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var claude, flash atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/flash" {
					flash.Add(1)
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, testMessageResponse)
					return
				}
				claude.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"per-minute throttle"}}`)
			}))
			defer upstream.Close()
			f := testClaudeConfig(t)
			p := f.Providers["endpoint"]
			p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
			f.Providers["endpoint"] = p
			f.Providers["flash"] = providerDefinition{Protocol: "anthropic", BaseURL: "https://example.invalid", MessagesPath: "/flash", Billing: "subscription", Auth: authDefinition{Type: "env", Name: "RETENTION_TEST_KEY"}}
			m := f.Models["model"]
			m.Provider = "flash"
			m.Upstream = "glm-5.3-flash"
			f.Models["flash"] = m
			f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "flash"}}}
			t.Setenv("RETENTION_TEST_KEY", "test-only-token")
			cfg := compileFixture(t, f)
			for id, provider := range cfg.Providers {
				provider.BaseURL = upstream.URL
				cfg.Providers[id] = provider
			}
			seedTestCredentials(t, cfg)
			s := testProxy(t, cfg)
			s.claudeUse.snapshots = map[string]claudeUsageSnapshot{}
			for _, name := range []string{"first", "second"} {
				s.claudeUse.snapshots[name] = claudeUsageSnapshot{Profile: name, Source: "oauth-api", FetchedAt: time.Now(), FiveHour: claudeUsageWindow{Utilization: tc.fiveHour, ResetsAt: time.Now().Add(time.Hour)}}
			}
			out := sendTestRequest(s, plainTestRequest)
			if flash.Load() != tc.wantFlash {
				t.Fatalf("flash calls=%d want %d (claude=%d status=%d body=%s)", flash.Load(), tc.wantFlash, claude.Load(), out.Code, out.Body.String())
			}
			if out.Code != tc.wantStatus {
				t.Fatalf("status=%d want %d body=%s", out.Code, tc.wantStatus, out.Body.String())
			}
		})
	}
}

func TestLogCompletionsGateControlsHappyPathSilence(t *testing.T) {
	newServer := func(logCompletions bool) *proxyServer {
		return &proxyServer{cfg: config{Logging: loggingConfig{LogCompletions: logCompletions}}}
	}
	capture := func(t *testing.T, fn func()) string {
		t.Helper()
		var buf bytes.Buffer
		prev := log.Writer()
		log.SetOutput(&buf)
		defer log.SetOutput(prev)
		fn()
		return buf.String()
	}
	call := func(s *proxyServer) {
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		stats := &streamStats{}
		s.logCompletion(r, modelConfig{Requested: "glm-5.4"}, "ollama", 0, http.StatusOK, time.Now().Add(-50*time.Millisecond), time.Now(), nil, stats)
	}

	t.Run("silent by default", func(t *testing.T) {
		out := capture(t, func() { call(newServer(false)) })
		if strings.Contains(out, "request complete") {
			t.Fatalf("expected silence without logCompletions, got %q", out)
		}
	})
	t.Run("logged when enabled", func(t *testing.T) {
		out := capture(t, func() { call(newServer(true)) })
		if !strings.Contains(out, "request complete") {
			t.Fatalf("expected completion log with logCompletions, got %q", out)
		}
		if !strings.Contains(out, `model="glm-5.4"`) {
			t.Fatalf("expected model attribution in log line, got %q", out)
		}
	})
}

func TestClaudePoolRetentionReleasesOnUpstreamOverload(t *testing.T) {
	var claude, flash atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flash" {
			flash.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
			return
		}
		claude.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
	}))
	defer upstream.Close()
	f := testClaudeConfig(t)
	p := f.Providers["endpoint"]
	p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
	f.Providers["endpoint"] = p
	f.Providers["flash"] = providerDefinition{Protocol: "anthropic", BaseURL: "https://example.invalid", MessagesPath: "/flash", Billing: "subscription", Auth: authDefinition{Type: "env", Name: "RETENTION_TEST_KEY"}}
	m := f.Models["model"]
	m.Provider = "flash"
	m.Upstream = "glm-5.3-flash"
	f.Models["flash"] = m
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "flash"}}}
	t.Setenv("RETENTION_TEST_KEY", "test-only-token")
	cfg := compileFixture(t, f)
	for id, provider := range cfg.Providers {
		provider.BaseURL = upstream.URL
		cfg.Providers[id] = provider
	}
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	s.claudeUse.snapshots = map[string]claudeUsageSnapshot{}
	for _, name := range []string{"first", "second"} {
		s.claudeUse.snapshots[name] = claudeUsageSnapshot{Profile: name, Source: "oauth-api", FetchedAt: time.Now(), FiveHour: claudeUsageWindow{Utilization: 10, ResetsAt: time.Now().Add(time.Hour)}}
	}
	out := sendTestRequest(s, plainTestRequest)
	// Quota headroom exists, but the pool failures are upstream congestion, not
	// rate-limit-shaped: holding the chain would retry-loop the client against a
	// degraded service while healthy subscription capacity idles.
	if flash.Load() != 1 {
		t.Fatalf("overload must release the cascade: flash calls=%d want 1 (claude=%d status=%d body=%s)", flash.Load(), claude.Load(), out.Code, out.Body.String())
	}
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", out.Code, out.Body.String())
	}
}

func TestClaudePoolRetentionSaturationValveReleases(t *testing.T) {
	for _, tc := range []struct {
		name         string
		saturatedFor time.Duration
		wantFlash    int32
		wantStatus   int
	}{
		{"fresh saturation still holds", 5 * time.Second, 0, http.StatusTooManyRequests},
		{"sustained saturation releases the cascade", 200 * time.Second, 1, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var claude, flash atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/flash" {
					flash.Add(1)
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, testMessageResponse)
					return
				}
				claude.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"per-minute throttle"}}`)
			}))
			defer upstream.Close()
			f := testClaudeConfig(t)
			p := f.Providers["endpoint"]
			p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
			f.Providers["endpoint"] = p
			f.Providers["flash"] = providerDefinition{Protocol: "anthropic", BaseURL: "https://example.invalid", MessagesPath: "/flash", Billing: "subscription", Auth: authDefinition{Type: "env", Name: "RETENTION_TEST_KEY"}}
			m := f.Models["model"]
			m.Provider = "flash"
			m.Upstream = "glm-5.3-flash"
			f.Models["flash"] = m
			f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "flash"}}}
			t.Setenv("RETENTION_TEST_KEY", "test-only-token")
			cfg := compileFixture(t, f)
			for id, provider := range cfg.Providers {
				provider.BaseURL = upstream.URL
				cfg.Providers[id] = provider
			}
			seedTestCredentials(t, cfg)
			s := testProxy(t, cfg)
			s.claudeUse.snapshots = map[string]claudeUsageSnapshot{}
			for _, name := range []string{"first", "second"} {
				s.claudeUse.snapshots[name] = claudeUsageSnapshot{Profile: name, Source: "oauth-api", FetchedAt: time.Now(), FiveHour: claudeUsageWindow{Utilization: 10, ResetsAt: time.Now().Add(time.Hour)}}
			}
			s.claudePoolSaturatedSince = map[string]int64{
				s.claudePoolSaturationClockKey(cfg.Models["test"]): time.Now().Add(-tc.saturatedFor).Unix(),
			}
			out := sendTestRequest(s, plainTestRequest)
			if flash.Load() != tc.wantFlash {
				t.Fatalf("flash calls=%d want %d (claude=%d status=%d body=%s)", flash.Load(), tc.wantFlash, claude.Load(), out.Code, out.Body.String())
			}
			if out.Code != tc.wantStatus {
				t.Fatalf("status=%d want %d body=%s", out.Code, tc.wantStatus, out.Body.String())
			}
		})
	}
}

func TestClaudePoolSuccessResetsSaturationClock(t *testing.T) {
	var claude atomic.Int32
	upstream := countingUpstream(t, &claude, http.StatusOK, testMessageResponse, nil)
	defer upstream.Close()
	f := testClaudeConfig(t)
	p := f.Providers["endpoint"]
	p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
	f.Providers["endpoint"] = p
	cfg := compileFixture(t, f)
	for id, provider := range cfg.Providers {
		provider.BaseURL = upstream.URL
		cfg.Providers[id] = provider
	}
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	s.claudeUse.snapshots = map[string]claudeUsageSnapshot{
		"first": {Profile: "first", Source: "oauth-api", FetchedAt: time.Now(), FiveHour: claudeUsageWindow{Utilization: 10, ResetsAt: time.Now().Add(time.Hour)}},
	}
	clockKey := s.claudePoolSaturationClockKey(cfg.Models["test"])
	s.claudePoolSaturatedSince = map[string]int64{clockKey: time.Now().Add(-time.Hour).Unix()}
	out := sendTestRequest(s, plainTestRequest)
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", out.Code, out.Body.String())
	}
	if got := s.claudePoolSaturatedSince[clockKey]; got != 0 {
		t.Fatalf("saturation clock=%d want 0 after a pool success (map=%v seedKey=%q)", got, s.claudePoolSaturatedSince, clockKey)
	}
}

func TestClaudePoolSaturationValveIsolatedPerModelFamily(t *testing.T) {
	cfg := compileFixture(t, testClaudeConfig(t))
	s := testProxy(t, cfg)
	sonnet := modelConfig{Provider: "endpoint", Upstream: "claude-sonnet-5-5", Requested: "claude-sonnet-5-5"}
	opus := modelConfig{Provider: "endpoint", Upstream: "claude-opus-5-5", Requested: "claude-opus-5-5"}
	s.claudePoolSaturatedSince = map[string]int64{
		s.claudePoolSaturationClockKey(sonnet): time.Now().Add(-time.Hour).Unix(),
	}
	if !s.claudePoolSaturationValveOpen(sonnet) {
		t.Fatal("sonnet valve must open once saturation exceeds the budget")
	}
	s.clearClaudePoolSaturation(opus)
	if !s.claudePoolSaturationValveOpen(sonnet) {
		t.Fatal("an opus success cleared the sonnet saturation clock")
	}
	s.clearClaudePoolSaturation(sonnet)
	if s.claudePoolSaturationValveOpen(sonnet) {
		t.Fatal("a sonnet success did not clear its own saturation clock")
	}
}

func TestMinMaxTokensFloorAppliesPerLeg(t *testing.T) {
	s := &proxyServer{cfg: config{Providers: map[string]providerConfig{
		"endpoint": {},
	}}}
	body := []byte(`{"model":"glm","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`)
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	readOut := func(out []byte) float64 {
		var parsed map[string]any
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("output not valid json: %v", err)
		}
		v, _ := parsed["max_tokens"].(float64)
		return v
	}

	t.Run("small budget raised to the floor", func(t *testing.T) {
		out, err := s.buildAttemptBody(body, payload, modelConfig{Upstream: "glm-5.4", MinMaxTokens: 1024}, "endpoint", "/v1/messages")
		if err != nil {
			t.Fatal(err)
		}
		if got := readOut(out); got != 1024 {
			t.Fatalf("max_tokens=%v want 1024", got)
		}
	})
	t.Run("larger budget passes through", func(t *testing.T) {
		large := []byte(`{"model":"glm","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`)
		var lp map[string]any
		if err := json.Unmarshal(large, &lp); err != nil {
			t.Fatal(err)
		}
		out, err := s.buildAttemptBody(large, lp, modelConfig{Upstream: "glm-5.4", MinMaxTokens: 1024}, "endpoint", "/v1/messages")
		if err != nil {
			t.Fatal(err)
		}
		if got := readOut(out); got != 4096 {
			t.Fatalf("max_tokens=%v want 4096 untouched", got)
		}
	})
	t.Run("no floor configured leaves budget untouched", func(t *testing.T) {
		out, err := s.buildAttemptBody(body, payload, modelConfig{Upstream: "glm-5.4"}, "endpoint", "/v1/messages")
		if err != nil {
			t.Fatal(err)
		}
		if got := readOut(out); got != 50 {
			t.Fatalf("max_tokens=%v want 50 untouched", got)
		}
	})
	t.Run("count_tokens path exempt", func(t *testing.T) {
		out, err := s.buildAttemptBody(body, payload, modelConfig{Upstream: "glm-5.4", MinMaxTokens: 1024}, "endpoint", "/v1/messages/count_tokens")
		if err != nil {
			t.Fatal(err)
		}
		if got := readOut(out); got != 50 {
			t.Fatalf("max_tokens=%v want 50 on count_tokens", got)
		}
	})
}

func TestCountTokensRewritesModelAlias(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Model != "claude-haiku-5-5" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"unknown model"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"input_tokens":123}`)
	}))
	defer upstream.Close()
	f := testConfig(upstream.URL, "anthropic")
	m := f.Models["model"]
	m.Upstream = "claude-haiku-5-5"
	f.Models["model"] = m
	f.Aliases["alias-haiku"] = "main"
	s := testProxy(t, compileFixture(t, f))
	cacheKey := "endpoint|claude-haiku-5-5"
	t.Cleanup(func() { countTokensUnsupported.Delete(cacheKey) })
	countRequest := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"alias-haiku","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)))
		return w
	}
	out := countRequest()
	if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"input_tokens":123`) {
		t.Fatalf("alias count_tokens status=%d body=%s", out.Code, out.Body.String())
	}
	// A poisoned unsupported cache would answer locally instead of upstream.
	out = countRequest()
	if calls.Load() != 2 || !strings.Contains(out.Body.String(), `"input_tokens":123`) {
		t.Fatalf("count_tokens cache poisoned: calls=%d body=%s", calls.Load(), out.Body.String())
	}
	if _, ok := countTokensUnsupported.Load(cacheKey); ok {
		t.Fatal("count_tokens unsupported cache recorded a rewritten request")
	}
}

// fakeKeychain installs a `security` shim serving the credential JSON held in a
// mutable file so tests can rotate an OAuth token mid-flight.
func fakeKeychain(t *testing.T) (writeToken func(string)) {
	t.Helper()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token.json")
	writeToken = func(token string) {
		body := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":4102444800000}}`, token)
		if err := os.WriteFile(tokenPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\n/bin/cat '" + tokenPath + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "security"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return writeToken
}

func claudeRefreshRaceFixture(t *testing.T, service string) (*proxyServer, claudeUsageProfile, *httptest.Server, *atomic.Int32, *[]string, *sync.Mutex) {
	t.Helper()
	var calls atomic.Int32
	auths := &[]string{}
	var mu sync.Mutex
	var server *proxyServer
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/oauth/usage" {
			io.WriteString(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":10}}`)
			return
		}
		mu.Lock()
		*auths = append(*auths, r.Header.Get("Authorization"))
		mu.Unlock()
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(upstream.Close)
	profile := testClaudeProfile(t, "primary", service, "oauth-race")
	server = testProxy(t, config{
		Providers: map[string]providerConfig{"anthropic": {BaseURL: upstream.URL}},
		ClaudeUsage: claudeUsageConfig{
			Provider: "anthropic", AutoSelectAccounts: true,
			EligibleUpstreams: []string{"claude-fable-5"}, FiveHourThresholdPct: 95, SevenDayThresholdPct: 95,
			CacheTTLSeconds: 300, StaleTTLSeconds: 1800, RequestTimeoutMS: 1000,
			AccountProfiles: map[string]claudeUsageProfile{"primary": profile}, AccountPool: []string{"primary"},
		},
	})
	return server, profile, upstream, &calls, auths, &mu
}

func claudeRaceRequest(server *proxyServer) (upstreamResponse, error) {
	selected := modelConfig{Provider: "anthropic", Upstream: "claude-fable-5", Requested: "claude-fable-5"}
	body := []byte(`{"model":"claude-fable-5","messages":[{"role":"user","content":"hello"}]}`)
	payload := map[string]any{"model": "claude-fable-5", "messages": []any{map[string]any{"role": "user", "content": "hello"}}}
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:48104/v1/messages", bytes.NewReader(body))
	return server.doWithFallbacks(context.Background(), request, body, payload, selected)
}

func TestClaudeOAuthRefreshWaitsInsteadOfSendingStaleToken(t *testing.T) {
	const service = "test-refresh-wait-service"
	writeToken := fakeKeychain(t)
	writeToken("sk-ant-oat-old")
	claudeOAuthCredentials.Store(service, cachedClaudeOAuthCredential{token: "sk-ant-oat-old", fetchedAt: time.Now()})
	t.Cleanup(func() { claudeOAuthCredentials.Delete(service) })

	server, profile, _, calls, auths, mu := claudeRefreshRaceFixture(t, service)
	runnerStarted := make(chan struct{})
	release := make(chan struct{})
	server.claudeRefreshRunner = func(_ context.Context, _ claudeUsageProfile) error {
		close(runnerStarted)
		<-release
		writeToken("sk-ant-oat-new")
		return nil
	}
	server.triggerClaudeOAuthRefresh(profile)
	<-runnerStarted

	type outcome struct {
		resp upstreamResponse
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := claudeRaceRequest(server)
		done <- outcome{resp, err}
	}()
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("request raced past an in-flight OAuth refresh")
	}
	close(release)
	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.resp.resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if calls.Load() != 1 || len(*auths) != 1 || (*auths)[0] != "Bearer sk-ant-oat-new" {
		t.Fatalf("attempt did not wait for rotated credential: auths=%v", *auths)
	}
	if blocked, _ := server.providerBlocked("anthropic@primary"); blocked {
		t.Fatal("profile blocked despite successful refresh wait")
	}
}

func TestClaudeOAuthRefreshRaceRetriesOnceWithoutAuthBlock(t *testing.T) {
	t.Run("401 during refresh retries with rotated token", func(t *testing.T) {
		const service = "test-refresh-race-service"
		writeToken := fakeKeychain(t)
		writeToken("sk-ant-oat-old")
		claudeOAuthCredentials.Store(service, cachedClaudeOAuthCredential{token: "sk-ant-oat-old", fetchedAt: time.Now()})
		t.Cleanup(func() { claudeOAuthCredentials.Delete(service) })

		var calls atomic.Int32
		var mu sync.Mutex
		var auths []string
		var server *proxyServer
		profile := testClaudeProfile(t, "primary", service, "oauth-race-401")
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/oauth/usage" {
				io.WriteString(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":10}}`)
				return
			}
			n := calls.Add(1)
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			if n == 1 {
				// The upstream revoked the old token because a refresh just ran.
				server.claudeRefreshRunner = func(_ context.Context, _ claudeUsageProfile) error {
					writeToken("sk-ant-oat-new")
					return nil
				}
				server.triggerClaudeOAuthRefresh(profile)
				server.waitForClaudeRefresh(context.Background(), profile)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"token revoked"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
		}))
		defer upstream.Close()
		server = testProxy(t, config{
			Providers: map[string]providerConfig{"anthropic": {BaseURL: upstream.URL}},
			ClaudeUsage: claudeUsageConfig{
				Provider: "anthropic", AutoSelectAccounts: true,
				EligibleUpstreams: []string{"claude-fable-5"}, FiveHourThresholdPct: 95, SevenDayThresholdPct: 95,
				CacheTTLSeconds: 300, StaleTTLSeconds: 1800, RequestTimeoutMS: 1000,
				AccountProfiles: map[string]claudeUsageProfile{"primary": profile}, AccountPool: []string{"primary"},
			},
		})

		response, err := claudeRaceRequest(server)
		if err != nil {
			t.Fatal(err)
		}
		defer response.resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		if calls.Load() != 2 || auths[1] != "Bearer sk-ant-oat-new" {
			t.Fatalf("refresh race did not retry with rotated credential: calls=%d auths=%v", calls.Load(), auths)
		}
		if blocked, _ := server.providerBlocked("anthropic@primary"); blocked {
			t.Fatal("refresh-race 401 marked the profile auth_exhausted")
		}
	})

	t.Run("401 without refresh marks auth_exhausted", func(t *testing.T) {
		const service = "test-refresh-control-service"
		writeToken := fakeKeychain(t)
		writeToken("sk-ant-oat-old")
		claudeOAuthCredentials.Store(service, cachedClaudeOAuthCredential{token: "sk-ant-oat-old", fetchedAt: time.Now()})
		t.Cleanup(func() { claudeOAuthCredentials.Delete(service) })

		profile := testClaudeProfile(t, "primary", service, "oauth-control-401")
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/oauth/usage" {
				io.WriteString(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":10}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"token revoked"}}`)
		}))
		defer upstream.Close()
		server := testProxy(t, config{
			Providers: map[string]providerConfig{"anthropic": {BaseURL: upstream.URL}},
			ClaudeUsage: claudeUsageConfig{
				Provider: "anthropic", AutoSelectAccounts: true,
				EligibleUpstreams: []string{"claude-fable-5"}, FiveHourThresholdPct: 95, SevenDayThresholdPct: 95,
				CacheTTLSeconds: 300, StaleTTLSeconds: 1800, RequestTimeoutMS: 1000,
				AccountProfiles: map[string]claudeUsageProfile{"primary": profile}, AccountPool: []string{"primary"},
			},
		})
		triggered := make(chan claudeUsageProfile, 1)
		server.claudeRefreshRunner = func(_ context.Context, p claudeUsageProfile) error {
			triggered <- p
			return nil
		}
		response, err := claudeRaceRequest(server)
		if err == nil && response.resp != nil {
			response.resp.Body.Close()
		}
		blocked, state := server.providerBlocked("anthropic@primary")
		if !blocked || state.Reason != "auth_exhausted" {
			t.Fatalf("plain 401 did not mark auth_exhausted: blocked=%v state=%+v", blocked, state)
		}
		select {
		case <-triggered:
		case <-time.After(2 * time.Second):
			t.Fatal("plain 401 did not trigger a credential refresh")
		}
		waitForTestClaudeRefresh(t, server)
	})
}

func TestChainDeadlineCapsClaudeUpstreamRetries(t *testing.T) {
	previous := defaultFallbackChainHeaderBudget
	defaultFallbackChainHeaderBudget = 4 * time.Second
	t.Cleanup(func() { defaultFallbackChainHeaderBudget = previous })

	var claude, backup atomic.Int32
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backup" {
			backup.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
			return
		}
		claude.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); upstream.Close() })
	f := testClaudeConfig(t)
	for _, id := range []string{"third", "fourth"} {
		f.Profiles[id] = profileDefinition{Command: []string{"claude"}, ConfigDir: filepath.Join(t.TempDir(), id)}
	}
	f.AccountPools["shared"] = accountPoolDefinition{Profiles: []string{"first", "second", "third", "fourth"}, StickySeconds: 90}
	f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, MessagesPath: "/backup", Billing: "local", Auth: authDefinition{Type: "none"}}
	m := f.Models["model"]
	m.Provider, m.Upstream = "backup", "backup-model"
	f.Models["backup"] = m
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "backup"}}}
	cfg := compileFixture(t, f)
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	out := sendTestRequest(s, `{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
	if claude.Load() != 2 || backup.Load() != 1 {
		t.Fatalf("chain_deadline burned pool accounts: claude=%d backup=%d want 2/1", claude.Load(), backup.Load())
	}
}

func TestPinnedChainNotDeadlockedByPoolRetentionGate(t *testing.T) {
	var claude, backup atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backup" {
			backup.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
			return
		}
		claude.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"per-minute throttle"}}`)
	}))
	defer upstream.Close()
	f := testClaudeConfig(t)
	p := f.Providers["endpoint"]
	p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
	f.Providers["endpoint"] = p
	f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, MessagesPath: "/backup", Billing: "local", Auth: authDefinition{Type: "none"}}
	m := f.Models["model"]
	m.Provider, m.Upstream = "backup", "glm-5.3-flash"
	f.Models["glm"] = m
	f.Chains["main"] = chainDefinition{AccountScope: "pinned", Steps: []chainStep{{Model: "model"}, {Model: "glm"}}}
	cfg := compileFixture(t, f)
	for id, provider := range cfg.Providers {
		provider.BaseURL = upstream.URL
		cfg.Providers[id] = provider
	}
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	s.claudeUse.snapshots = map[string]claudeUsageSnapshot{}
	for _, name := range []string{"first", "second"} {
		s.claudeUse.snapshots[name] = claudeUsageSnapshot{Profile: name, Source: "oauth-api", FetchedAt: time.Now(), FiveHour: claudeUsageWindow{Utilization: 10, ResetsAt: time.Now().Add(time.Hour)}}
	}
	selected := cfg.Models["test"]
	selected.Requested = "test"
	payload := map[string]any{"model": "test", "messages": []any{map[string]any{"role": "user", "content": "hello"}}}
	s.refreshClaudeAccountLease(routingStickyKey(selected, payload), cfg.ClaudeUsage.AccountProfiles["first"])
	out := sendTestRequest(s, `{"model":"test","messages":[{"role":"user","content":"hello"}]}`)
	if out.Code != http.StatusOK || backup.Load() != 1 {
		t.Fatalf("pinned chain deadlocked on retention gate: status=%d claude=%d backup=%d body=%s", out.Code, claude.Load(), backup.Load(), out.Body.String())
	}
}

func TestSingleRouteClaudeTransportRetriesOnceOnSameAccount(t *testing.T) {
	newUpstream := func(t *testing.T, onClaude func(w http.ResponseWriter, r *http.Request), extra map[string]http.HandlerFunc) (*httptest.Server, *atomic.Int32, *[]string, *sync.Mutex) {
		t.Helper()
		var calls atomic.Int32
		var mu sync.Mutex
		var auths []string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/oauth/usage" {
				io.WriteString(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":10}}`)
				return
			}
			for path, h := range extra {
				if r.URL.Path == path {
					h(w, r)
					return
				}
			}
			calls.Add(1)
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			onClaude(w, r)
		}))
		t.Cleanup(upstream.Close)
		return upstream, &calls, &auths, &mu
	}
	hijackClose := func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			panic("upstream does not support hijack")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			panic(err)
		}
		conn.Close()
	}
	okBody := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}
	fixture := func(t *testing.T, upstreamURL string, extra map[string]http.HandlerFunc, steps []chainStep) *proxyServer {
		f := testClaudeConfig(t)
		if len(extra) > 0 {
			f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstreamURL, MessagesPath: "/backup", Billing: "local", Auth: authDefinition{Type: "none"}}
			m := f.Models["model"]
			m.Provider, m.Upstream = "backup", "backup-model"
			f.Models["backup"] = m
		}
		f.Chains["main"] = chainDefinition{Steps: steps}
		cfg := compileFixture(t, f)
		p := cfg.Providers["endpoint"]
		p.BaseURL = upstreamURL
		cfg.Providers["endpoint"] = p
		seedTestCredentials(t, cfg)
		return testProxy(t, cfg)
	}

	t.Run("single-route transport blip recovers on same account", func(t *testing.T) {
		var n atomic.Int32
		upstream, calls, auths, mu := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				hijackClose(w, r)
				return
			}
			okBody(w, r)
		}, nil)
		s := fixture(t, upstream.URL, nil, []chainStep{{Model: "model"}})
		out := sendTestRequest(s, plainTestRequest)
		if out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if calls.Load() != 2 || len(*auths) != 2 || (*auths)[0] != (*auths)[1] {
			t.Fatalf("expected one retry on the same account: calls=%d auths=%v", calls.Load(), *auths)
		}
	})

	t.Run("single-route persistent transport failure stops after one retry", func(t *testing.T) {
		upstream, calls, _, _ := newUpstream(t, hijackClose, nil)
		s := fixture(t, upstream.URL, nil, []chainStep{{Model: "model"}})
		out := sendTestRequest(s, plainTestRequest)
		if out.Code != http.StatusBadGateway {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		if calls.Load() != 2 {
			t.Fatalf("expected exactly one retry, never the second account: calls=%d", calls.Load())
		}
	})

	t.Run("multi-route chain does not retry Claude before fallback", func(t *testing.T) {
		var backup atomic.Int32
		upstream, calls, _, _ := newUpstream(t, hijackClose, map[string]http.HandlerFunc{
			"/backup": func(w http.ResponseWriter, r *http.Request) { backup.Add(1); okBody(w, r) },
		})
		s := fixture(t, upstream.URL, map[string]http.HandlerFunc{"/backup": okBody}, []chainStep{{Model: "model"}, {Model: "backup"}})
		out := sendTestRequest(s, plainTestRequest)
		if out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		if calls.Load() != 1 || backup.Load() != 1 {
			t.Fatalf("fallback chain retried claude before cascading: claude=%d backup=%d", calls.Load(), backup.Load())
		}
	})
}

func TestRouteIncompatible400SkipsRemainingClaudeAccountsWithoutTrippingCircuit(t *testing.T) {
	var claude, backup atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backup" {
			backup.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
			return
		}
		claude.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+"`temperature`"+` is deprecated for this model."}}`)
	}))
	defer upstream.Close()
	f := testClaudeConfig(t)
	f.Profiles["third"] = profileDefinition{Command: []string{"claude"}, ConfigDir: filepath.Join(t.TempDir(), "third")}
	f.AccountPools["shared"] = accountPoolDefinition{Profiles: []string{"first", "second", "third"}, StickySeconds: 90}
	f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, MessagesPath: "/backup", Billing: "local", Auth: authDefinition{Type: "none"}}
	m := f.Models["model"]
	m.Provider, m.Upstream = "backup", "backup-model"
	f.Models["backup"] = m
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "backup"}}}
	cfg := compileFixture(t, f)
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	out := sendTestRequest(s, plainTestRequest)
	if out.Code != http.StatusOK || backup.Load() != 1 {
		t.Fatalf("status=%d claude=%d backup=%d body=%s", out.Code, claude.Load(), backup.Load(), out.Body.String())
	}
	if claude.Load() != 1 {
		t.Fatalf("route_incompatible iterated %d Claude accounts, want 1", claude.Load())
	}
	selected := cfg.Models["test"]
	for _, name := range []string{"first", "second", "third"} {
		if s.circuitOpen("endpoint@"+name, selected) {
			t.Fatalf("route_incompatible tripped the circuit for account %q", name)
		}
	}
}

func TestRateLimitErrorForwardsAnthropicRatelimitHeaders(t *testing.T) {
	var calls atomic.Int32
	upstream := countingUpstream(t, &calls, http.StatusTooManyRequests,
		`{"error":{"type":"rate_limit_error","message":"quota exceeded"}}`,
		map[string]string{
			"Anthropic-Ratelimit-Unified-Status":         "rejected",
			"Anthropic-Ratelimit-Unified-5h-Utilization": "1.0",
			"Retry-After":                              "30",
			"X-Upstream-Internal":                      "secret",
		})
	defer upstream.Close()
	f := testClaudeConfig(t)
	f.AccountPools["hot"] = accountPoolDefinition{Profiles: []string{"first"}}
	f.AccountPools["locked"] = accountPoolDefinition{Profiles: []string{"second"}, RequireClaudeCLI: true}
	m := f.Models["model"]
	m.AccountPool = "hot"
	f.Models["model"] = m
	m.AccountPool = "locked"
	f.Models["locked"] = m
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "locked"}}}
	cfg := compileFixture(t, f)
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	// Leg 1 429s (rate-limit headers captured); leg 2 is refused locally by the
	// requireClaudeCLI pool guard, so the captured rate limit is the error the
	// client sees. Its Anthropic contract headers must survive, but unrelated
	// upstream internals must not leak.
	out := sendTestRequest(s, plainTestRequest)
	if out.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
	if got := out.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
		t.Fatalf("Anthropic-Ratelimit-Unified-Status=%q", got)
	}
	if got := out.Header().Get("Anthropic-Ratelimit-Unified-5h-Utilization"); got != "1.0" {
		t.Fatalf("Anthropic-Ratelimit-Unified-5h-Utilization=%q", got)
	}
	if out.Header().Get("Retry-After") == "" {
		t.Fatal("Retry-After missing")
	}
	if got := out.Header().Get("X-Upstream-Internal"); got != "" {
		t.Fatalf("upstream internal header leaked: %q", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls=%d, want 1", calls.Load())
	}
}

func TestConcurrencyCapUsesShortRetryAndStripsExhaustedHeaders(t *testing.T) {
	now := time.Now()
	skips := &routeSkips{}
	skips.note("concurrency_cap")
	skips.noteRetry(now.Add(2 * time.Second))
	for i := 0; i < 3; i++ {
		skips.note("claude_configured_quota_limit")
		skips.noteClaudeReset(now.Add(48 * time.Hour))
	}
	last := &upstreamRateLimitError{
		retryAt: now.Add(48 * time.Hour),
		reason:  "quota_or_rate_limit",
		headers: http.Header{
			"Anthropic-Ratelimit-Unified-Status":    []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d-Status": []string{"rejected"},
			"Anthropic-Ratelimit-Unified-7d-Reset":  []string{"1797159600"},
		},
	}
	got := skips.rateLimitError("claude-opus-5-5", last)
	if got.reason != "concurrency_cap" {
		t.Fatalf("reason=%q, want concurrency_cap", got.reason)
	}
	if got.headers != nil {
		t.Fatalf("headers=%v, want nil when an eligible account is only at concurrency_cap", got.headers)
	}
	if delay := time.Until(got.retryAt); delay <= 0 || delay > 3*time.Second {
		t.Fatalf("retryAt delay=%s, want <= 3s (got message=%q)", delay, got.message)
	}
	if !strings.Contains(got.message, "; earliest route recovery in 2s") && !strings.Contains(got.message, "; earliest route recovery in 1s") {
		t.Fatalf("unexpected recovery message: %q", got.message)
	}
}

func TestPerModelConcurrencyCapsIsolateOpusFromSonnet(t *testing.T) {
	f := testClaudeConfig(t)
	f.AccountPools["claude"] = accountPoolDefinition{
		Profiles:                []string{"first"},
		MaxConcurrentPerProfile: 0,
		MaxConcurrentPerModel: map[string]int{
			"claude-opus-5-5":   2,
			"claude-sonnet-5-5": 3,
		},
	}
	opus := f.Models["model"]
	opus.AccountPool = "claude"
	opus.Upstream = "claude-opus-5-5"
	f.Models["opus"] = opus
	sonnet := f.Models["model"]
	sonnet.AccountPool = "claude"
	sonnet.Upstream = "claude-sonnet-5-5"
	f.Models["sonnet"] = sonnet
	f.Chains["opus"] = chainDefinition{Steps: []chainStep{{Model: "opus"}}}
	f.Chains["sonnet"] = chainDefinition{Steps: []chainStep{{Model: "sonnet"}}}
	f.Aliases["opus"] = "opus"
	f.Aliases["sonnet"] = "sonnet"
	cfg := compileFixture(t, f)
	s := testProxy(t, cfg)
	profile := cfg.ClaudeUsage.AccountProfiles["first"]
	opusCand := cfg.Models["opus"]
	sonnetCand := cfg.Models["sonnet"]

	var releases []func()
	for i := 0; i < 3; i++ {
		rel, ok := s.tryReserveClaudeAccount(profile, sonnetCand, false)
		if !ok {
			t.Fatalf("sonnet slot %d unexpectedly refused", i+1)
		}
		releases = append(releases, rel)
	}
	if _, ok := s.tryReserveClaudeAccount(profile, sonnetCand, false); ok {
		t.Fatal("4th sonnet slot exceeded per-model cap 3")
	}
	for i := 0; i < 2; i++ {
		rel, ok := s.tryReserveClaudeAccount(profile, opusCand, false)
		if !ok {
			t.Fatalf("opus slot %d starved by sonnet traffic", i+1)
		}
		releases = append(releases, rel)
	}
	if _, ok := s.tryReserveClaudeAccount(profile, opusCand, false); ok {
		t.Fatal("3rd opus slot exceeded per-model cap 2")
	}
	for _, rel := range releases {
		rel()
	}
	if len(s.claudeAccountInFlight) != 0 || len(s.claudeAccountModelInFlight) != 0 || len(s.claudeAccountBotInFlight) != 0 {
		t.Fatalf("in-flight maps leaked: global=%v model=%v bot=%v", s.claudeAccountInFlight, s.claudeAccountModelInFlight, s.claudeAccountBotInFlight)
	}

	bad := testClaudeConfig(t)
	bad.AccountPools["claude"] = accountPoolDefinition{
		Profiles:              []string{"first"},
		MaxConcurrentPerModel: map[string]int{"claude-opus-5-5": -1},
	}
	raw, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeFileConfig(filepath.Join(t.TempDir(), "config.json"), raw); err == nil {
		t.Fatal("negative per-model concurrency cap compiled without error")
	}
}
