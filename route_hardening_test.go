package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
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
			s.claudePoolSaturatedSince.Store(time.Now().Add(-tc.saturatedFor).Unix())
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
	s.claudePoolSaturatedSince.Store(time.Now().Add(-time.Hour).Unix())
	out := sendTestRequest(s, plainTestRequest)
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", out.Code, out.Body.String())
	}
	if got := s.claudePoolSaturatedSince.Load(); got != 0 {
		t.Fatalf("saturation clock=%d want 0 after a pool success", got)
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
