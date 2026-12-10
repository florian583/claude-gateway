package main

import (
	"context"
	"encoding/json"
	"errors"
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

// writeTestClaudeIdentity seeds a synthetic userID + oauthAccount block the
// profile's identity cache reads, so metadata.user_id rewrites can be asserted
// per account without real credentials.
func writeTestClaudeIdentity(t *testing.T, dir, accountUUID, orgUUID, deviceID string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	identity := `{"userID":"` + deviceID + `","oauthAccount":{"accountUuid":"` + accountUUID + `","organizationUuid":"` + orgUUID + `"}}`
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(identity), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeMetadataAccountUUIDRewrittenPerProfile(t *testing.T) {
	profileDir := t.TempDir()
	writeTestClaudeIdentity(t, profileDir, "uuid-selected", "org-selected", "dev-selected")
	profile := claudeUsageProfile{Name: "first", CachePath: filepath.Join(profileDir, ".claude.json"), CredentialsService: "svc-first"}
	s := &proxyServer{cfg: config{
		ClaudeUsage: claudeUsageConfig{Provider: "endpoint"},
		Providers:   map[string]providerConfig{"endpoint": {Variant: "claude-subscription"}},
	}}

	t.Run("json envelope rewritten to selected account", func(t *testing.T) {
		userID := `{"account_uuid":"uuid-foreign","device_id":"dev-1","session_id":"sess-1"}`
		payload := map[string]any{"model": "test", "metadata": map[string]any{"user_id": userID}}
		raw, _ := json.Marshal(payload)
		out, err := s.buildAttemptBody(raw, payload, modelConfig{Upstream: "claude-haiku-5-5"}, "endpoint", "/v1/messages", profile)
		if err != nil {
			t.Fatal(err)
		}
		var rewritten struct {
			Metadata struct {
				UserID string `json:"user_id"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(out, &rewritten); err != nil {
			t.Fatal(err)
		}
		var identity map[string]any
		if err := json.Unmarshal([]byte(rewritten.Metadata.UserID), &identity); err != nil {
			t.Fatalf("rewritten user_id is not JSON: %s", rewritten.Metadata.UserID)
		}
		if identity["account_uuid"] != "uuid-selected" || identity["device_id"] != "dev-selected" || identity["session_id"] != "sess-1" {
			t.Fatalf("identity not rewritten per profile: %v", identity)
		}
		// The shared parsed payload must stay untouched for the next candidate.
		if payload["metadata"].(map[string]any)["user_id"] != userID {
			t.Fatal("shared payload metadata mutated in place")
		}
	})

	t.Run("json envelope cleared when profile has no account", func(t *testing.T) {
		anon := claudeUsageProfile{Name: "anon", CachePath: filepath.Join(t.TempDir(), ".claude.json")}
		userID := `{"account_uuid":"uuid-foreign"}`
		payload := map[string]any{"metadata": map[string]any{"user_id": userID}}
		raw, _ := json.Marshal(payload)
		out, err := s.buildAttemptBody(raw, payload, modelConfig{Upstream: "claude-haiku-5-5"}, "endpoint", "/v1/messages", anon)
		if err != nil {
			t.Fatal(err)
		}
		var rewritten struct {
			Metadata struct {
				UserID string `json:"user_id"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(out, &rewritten); err != nil {
			t.Fatal(err)
		}
		var identity map[string]any
		if err := json.Unmarshal([]byte(rewritten.Metadata.UserID), &identity); err != nil {
			t.Fatal(err)
		}
		if identity["account_uuid"] != "" {
			t.Fatalf("foreign account_uuid leaked upstream: %v", identity)
		}
	})

	t.Run("legacy string user_id rewritten", func(t *testing.T) {
		payload := map[string]any{"metadata": map[string]any{"user_id": "user_deadbeef_account_uuid-old_session_abc123"}}
		raw, _ := json.Marshal(payload)
		out, err := s.buildAttemptBody(raw, payload, modelConfig{Upstream: "claude-sonnet-5-5"}, "endpoint", "/v1/messages", profile)
		if err != nil {
			t.Fatal(err)
		}
		var rewritten struct {
			Metadata struct {
				UserID string `json:"user_id"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(out, &rewritten); err != nil {
			t.Fatal(err)
		}
		if rewritten.Metadata.UserID != "user_dev-selected_account_uuid-selected_session_abc123" {
			t.Fatalf("legacy user_id not rewritten: %s", rewritten.Metadata.UserID)
		}
	})

	t.Run("device_id preserved when profile has no userID", func(t *testing.T) {
		nodevDir := t.TempDir()
		writeTestClaudeIdentity(t, nodevDir, "uuid-nodev", "org-nodev", "")
		nodev := claudeUsageProfile{Name: "nodev", CachePath: filepath.Join(nodevDir, ".claude.json"), CredentialsService: "svc-nodev"}
		userID := `{"account_uuid":"uuid-foreign","device_id":"dev-keep","session_id":"sess-1"}`
		payload := map[string]any{"metadata": map[string]any{"user_id": userID}}
		raw, _ := json.Marshal(payload)
		out, err := s.buildAttemptBody(raw, payload, modelConfig{Upstream: "claude-haiku-5-5"}, "endpoint", "/v1/messages", nodev)
		if err != nil {
			t.Fatal(err)
		}
		var rewritten struct {
			Metadata struct {
				UserID string `json:"user_id"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(out, &rewritten); err != nil {
			t.Fatal(err)
		}
		var identity map[string]any
		if err := json.Unmarshal([]byte(rewritten.Metadata.UserID), &identity); err != nil {
			t.Fatal(err)
		}
		if identity["account_uuid"] != "uuid-nodev" || identity["device_id"] != "dev-keep" {
			t.Fatalf("device_id should be preserved when profile has no userID: %v", identity)
		}
	})

	t.Run("non-Claude provider left untouched", func(t *testing.T) {
		userID := `{"account_uuid":"uuid-foreign"}`
		payload := map[string]any{"metadata": map[string]any{"user_id": userID}}
		raw, _ := json.Marshal(payload)
		out, err := s.buildAttemptBody(raw, payload, modelConfig{Upstream: "claude-haiku-5-5"}, "gateway", "/v1/messages", profile)
		if err != nil {
			t.Fatal(err)
		}
		var rewritten struct {
			Metadata struct {
				UserID string `json:"user_id"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(out, &rewritten); err != nil {
			t.Fatal(err)
		}
		if rewritten.Metadata.UserID != userID {
			t.Fatalf("non-Claude metadata rewritten: %s", rewritten.Metadata.UserID)
		}
	})
}

// nonCLIFixture builds a requireClaudeCLI pool; calls to the Claude provider
// host are counted separately from the non-Claude backup leg.
func nonCLIFixture(t *testing.T, requireCLI bool, withFallback bool) (*proxyServer, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var claude, backup atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backup" {
			backup.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
			return
		}
		if r.URL.Path == "/api/oauth/usage" {
			io.WriteString(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":10}}`)
			return
		}
		claude.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(upstream.Close)
	f := testClaudeConfig(t)
	f.AccountPools["shared"] = accountPoolDefinition{Profiles: []string{"first", "second"}, StickySeconds: 90, RequireClaudeCLI: requireCLI}
	steps := []chainStep{{Model: "model"}}
	if withFallback {
		f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, MessagesPath: "/backup", Billing: "local", Auth: authDefinition{Type: "none"}}
		m := f.Models["model"]
		m.Provider, m.Upstream = "backup", "backup-model"
		f.Models["backup"] = m
		steps = append(steps, chainStep{Model: "backup"})
	}
	f.Chains["main"] = chainDefinition{Steps: steps}
	f.Chains["rig-main"] = chainDefinition{Steps: []chainStep{{Model: "model"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
	f.Aliases["rig-test"] = "rig-main"
	f.RigModels = map[string]string{"rig-test": "rig-test"}
	f.RigListen = "127.0.0.1:48105"
	cfg := compileFixture(t, f)
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	return testProxy(t, cfg), &claude, &backup
}

func sendTestRequestWithHeaders(s *proxyServer, payload string, headers map[string]string, rig bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(payload))
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	if rig {
		r = r.WithContext(context.WithValue(r.Context(), rigEndpointContextKey{}, true))
	}
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	return w
}

func TestNonCLISubscriptionGuardBlocksOnMainAllowsOnRig(t *testing.T) {
	t.Run("claude-only chain returns 400 with zero upstream calls", func(t *testing.T) {
		s, claude, _ := nonCLIFixture(t, true, false)
		for _, ua := range []string{"ai-sdk-anthropic/1.0", "node", "curl/8"} {
			out := sendTestRequestWithHeaders(s, plainTestRequest, map[string]string{"User-Agent": ua}, false)
			if out.Code != http.StatusBadRequest {
				t.Fatalf("ua=%q status=%d body=%s", ua, out.Code, out.Body.String())
			}
			if !strings.Contains(out.Body.String(), "invalid_request_error") || !strings.Contains(out.Body.String(), "non-CLI") {
				t.Fatalf("ua=%q unexpected body=%s", ua, out.Body.String())
			}
		}
		if claude.Load() != 0 {
			t.Fatalf("non-CLI guard spent %d upstream calls", claude.Load())
		}
	})

	t.Run("non-CLI request falls through to non-Claude leg", func(t *testing.T) {
		s, claude, backup := nonCLIFixture(t, true, true)
		out := sendTestRequestWithHeaders(s, plainTestRequest, map[string]string{"User-Agent": "ai-sdk-anthropic/1.0"}, false)
		if out.Code != http.StatusOK || backup.Load() != 1 {
			t.Fatalf("status=%d claude=%d backup=%d body=%s", out.Code, claude.Load(), backup.Load(), out.Body.String())
		}
		if claude.Load() != 0 {
			t.Fatalf("guard leaked %d Claude upstream calls", claude.Load())
		}
	})

	t.Run("claude-cli user agent still serves", func(t *testing.T) {
		s, claude, _ := nonCLIFixture(t, true, false)
		out := sendTestRequestWithHeaders(s, plainTestRequest, map[string]string{"User-Agent": "claude-cli/2.1.341 (external, cli)"}, false)
		if out.Code != http.StatusOK || claude.Load() != 1 {
			t.Fatalf("status=%d claude=%d body=%s", out.Code, claude.Load(), out.Body.String())
		}
	})

	t.Run("rig endpoint adapts non-CLI caller", func(t *testing.T) {
		s, claude, _ := nonCLIFixture(t, true, false)
		out := sendTestRequestWithHeaders(s, `{"model":"rig-test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"User-Agent": "ai-sdk-anthropic/1.0"}, true)
		if out.Code != http.StatusOK || claude.Load() != 1 {
			t.Fatalf("status=%d claude=%d body=%s", out.Code, claude.Load(), out.Body.String())
		}
	})
}

// TestRigMetadataIdentityPerServingProfile proves a :48105 rig request carries
// the serving profile's own device_id + account_uuid (from its .claude.json)
// rather than the shared hostname hash adaptRigClaudeRequest writes. The first
// profile's account 429s so both pool profiles are exercised in one request.
func TestRigMetadataIdentityPerServingProfile(t *testing.T) {
	var mu sync.Mutex
	captured := map[string]string{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/oauth/usage" {
			io.WriteString(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":10}}`)
			return
		}
		var body struct {
			Metadata struct {
				UserID string `json:"user_id"`
			} `json:"metadata"`
		}
		data, _ := io.ReadAll(r.Body)
		json.Unmarshal(data, &body)
		profile := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat-test-")
		mu.Lock()
		captured[profile] = body.Metadata.UserID
		mu.Unlock()
		if profile == "first" {
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"quota exceeded"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(upstream.Close)
	f := testClaudeConfig(t)
	f.Chains["rig-main"] = chainDefinition{Steps: []chainStep{{Model: "model"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
	f.Aliases["rig-test"] = "rig-main"
	f.RigModels = map[string]string{"rig-test": "rig-test"}
	f.RigListen = "127.0.0.1:48105"
	cfg := compileFixture(t, f)
	for id, identity := range map[string][3]string{
		"first":  {"uuid-first", "org-first", "dev-first"},
		"second": {"uuid-second", "org-second", "dev-second"},
	} {
		dir := cfg.ClaudeUsage.AccountProfiles[id].CachePath
		writeTestClaudeIdentity(t, filepath.Dir(dir), identity[0], identity[1], identity[2])
	}
	p := cfg.Providers["endpoint"]
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)

	out := sendTestRequestWithHeaders(s,
		`{"model":"rig-test","max_tokens":8,"system":"sys","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"User-Agent": "workload-runner"}, true)
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
	expect := map[string][2]string{"first": {"uuid-first", "dev-first"}, "second": {"uuid-second", "dev-second"}}
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("expected both profiles attempted, got %v", captured)
	}
	for profile, ids := range expect {
		var identity map[string]any
		if err := json.Unmarshal([]byte(captured[profile]), &identity); err != nil {
			t.Fatalf("profile %s upstream user_id not JSON: %q", profile, captured[profile])
		}
		if identity["account_uuid"] != ids[0] || identity["device_id"] != ids[1] {
			t.Fatalf("profile %s sent foreign identity %v", profile, identity)
		}
	}
}

func TestBotGuardrailsConcurrencyAndBudgetCaps(t *testing.T) {
	fixture := func(t *testing.T, pool accountPoolDefinition) *proxyServer {
		t.Helper()
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, testMessageResponse)
		}))
		t.Cleanup(upstream.Close)
		f := testClaudeConfig(t)
		f.AccountPools["shared"] = pool
		cfg := compileFixture(t, f)
		p := cfg.Providers["endpoint"]
		p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
		p.BaseURL = upstream.URL
		cfg.Providers["endpoint"] = p
		seedTestCredentials(t, cfg)
		return testProxy(t, cfg)
	}
	botRequest := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		r.Header.Set("X-Gateway-Workload", "reviewer-bot")
		return r
	}
	interactiveRequest := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	}
	seedSnapshots := func(s *proxyServer, fiveHour map[string]float64) {
		s.claudeUse.snapshots = map[string]claudeUsageSnapshot{}
		for name, pct := range fiveHour {
			s.claudeUse.snapshots[name] = claudeUsageSnapshot{
				Profile: name, Source: "oauth-api", FetchedAt: time.Now(),
				FiveHour: claudeUsageWindow{Utilization: pct, ResetsAt: time.Now().Add(time.Hour)},
				SevenDay: claudeUsageWindow{Utilization: 10, ResetsAt: time.Now().Add(24 * time.Hour)},
			}
		}
	}

	t.Run("bot concurrency cap spreads then rejects while interactive fits", func(t *testing.T) {
		s := fixture(t, accountPoolDefinition{
			Profiles: []string{"first", "second"}, StickySeconds: 90,
			MaxConcurrentPerProfile: 4, MaxBotConcurrentPerProfile: 1,
		})
		seedSnapshots(s, map[string]float64{"first": 10, "second": 10})
		candidate := s.cfg.Models["test"]
		ctx := context.Background()

		_, _, release1, err := s.selectClaudeProfile(ctx, botRequest(), "", true, candidate)
		if err != nil {
			t.Fatalf("first bot request rejected: %v", err)
		}
		profile2, _, release2, err := s.selectClaudeProfile(ctx, botRequest(), "", true, candidate)
		if err != nil {
			t.Fatalf("second bot request rejected: %v", err)
		}
		var capErr *upstreamRateLimitError
		if _, _, _, err := s.selectClaudeProfile(ctx, botRequest(), "", true, candidate); !errors.As(err, &capErr) || capErr.reason != "concurrency_cap" {
			t.Fatalf("third bot request not rejected by cap: err=%v", err)
		}
		// Interactive traffic keeps using the accounts the bot cap filled.
		if _, _, release3, err := s.selectClaudeProfile(ctx, interactiveRequest(), "", true, candidate); err != nil {
			t.Fatalf("interactive request rejected by bot cap: %v", err)
		} else {
			release3()
		}
		release1()
		release2()
		_ = profile2
		if len(s.claudeAccountInFlight) != 0 || len(s.claudeAccountBotInFlight) != 0 {
			t.Fatalf("in-flight counters leaked: %v %v", s.claudeAccountInFlight, s.claudeAccountBotInFlight)
		}
	})

	t.Run("bot budget caps exclude saturated accounts only for bots", func(t *testing.T) {
		s := fixture(t, accountPoolDefinition{
			Profiles: []string{"first", "second"}, StickySeconds: 90,
			BotMaxFiveHourPct: 50, BotMaxSevenDayPct: 75,
		})
		seedSnapshots(s, map[string]float64{"first": 55, "second": 10})
		candidate := s.cfg.Models["test"]
		ctx := context.Background()

		chosen, _, release, err := s.selectClaudeProfile(ctx, botRequest(), "", true, candidate)
		if err != nil {
			t.Fatalf("bot request rejected outright: %v", err)
		}
		if chosen.Name != "second" {
			t.Fatalf("bot landed on capped account %q, want second", chosen.Name)
		}
		release()

		// The same 55% account stays eligible for interactive traffic: pin a
		// sticky lease and confirm selection still returns it.
		sticky := "interactive-session"
		s.refreshClaudeAccountLease(sticky, s.cfg.ClaudeUsage.AccountProfiles["first"])
		chosen2, _, release2, err := s.selectClaudeProfile(ctx, interactiveRequest(), sticky, true, candidate)
		if err != nil {
			t.Fatalf("interactive request rejected: %v", err)
		}
		if chosen2.Name != "first" {
			t.Fatalf("interactive pin moved off the 55%% account: %q", chosen2.Name)
		}
		release2()
	})
}

// botGuardrailHTTPFixture builds a requireCLI-free pool whose snapshots are
// seeded, plus a backup leg when wanted. The claude counter only counts real
// inference calls to the Anthropic upstream.
func botGuardrailHTTPFixture(t *testing.T, pool accountPoolDefinition, withFallback bool) (*proxyServer, *atomic.Int32, *atomic.Int32) {
	t.Helper()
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
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(upstream.Close)
	f := testClaudeConfig(t)
	f.AccountPools["shared"] = pool
	steps := []chainStep{{Model: "model"}}
	if withFallback {
		f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, MessagesPath: "/backup", Billing: "local", Auth: authDefinition{Type: "none"}}
		m := f.Models["model"]
		m.Provider, m.Upstream = "backup", "backup-model"
		f.Models["backup"] = m
		steps = append(steps, chainStep{Model: "backup"})
	}
	f.Chains["main"] = chainDefinition{Steps: steps}
	cfg := compileFixture(t, f)
	p := cfg.Providers["endpoint"]
	p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	return testProxy(t, cfg), &claude, &backup
}

func seedAllSnapshots(s *proxyServer, fiveHourPct float64) {
	s.claudeUse.snapshots = map[string]claudeUsageSnapshot{}
	for name := range s.cfg.ClaudeUsage.AccountProfiles {
		s.claudeUse.snapshots[name] = claudeUsageSnapshot{
			Profile: name, Source: "oauth-api", FetchedAt: time.Now(),
			FiveHour: claudeUsageWindow{Utilization: fiveHourPct, ResetsAt: time.Now().Add(time.Hour)},
			SevenDay: claudeUsageWindow{Utilization: 10, ResetsAt: time.Now().Add(24 * time.Hour)},
		}
	}
}

func TestBotBudgetCapBlocksAllAccountsEndToEnd(t *testing.T) {
	bot := map[string]string{"X-Gateway-Workload": "reviewer-bot", "User-Agent": "claude-cli/2.1.341 (external, cli)"}

	t.Run("all accounts over bot budget cascades to non-Claude leg", func(t *testing.T) {
		s, claude, backup := botGuardrailHTTPFixture(t, accountPoolDefinition{
			Profiles: []string{"first", "second"}, StickySeconds: 90, BotMaxFiveHourPct: 50,
		}, true)
		seedAllSnapshots(s, 55)
		out := sendTestRequestWithHeaders(s, plainTestRequest, bot, false)
		if out.Code != http.StatusOK || backup.Load() != 1 || claude.Load() != 0 {
			t.Fatalf("status=%d claude=%d backup=%d body=%s", out.Code, claude.Load(), backup.Load(), out.Body.String())
		}
		out = sendTestRequestWithHeaders(s, plainTestRequest, map[string]string{"User-Agent": "claude-cli/2.1.341 (external, cli)"}, false)
		if out.Code != http.StatusOK || claude.Load() != 1 {
			t.Fatalf("interactive status=%d claude=%d body=%s", out.Code, claude.Load(), out.Body.String())
		}
	})

	t.Run("all accounts over bot budget fails cleanly on Claude-only chain", func(t *testing.T) {
		s, claude, _ := botGuardrailHTTPFixture(t, accountPoolDefinition{
			Profiles: []string{"first", "second"}, StickySeconds: 90, BotMaxFiveHourPct: 50,
		}, false)
		seedAllSnapshots(s, 55)
		out := sendTestRequestWithHeaders(s, plainTestRequest, bot, false)
		if out.Code == http.StatusOK || claude.Load() != 0 {
			t.Fatalf("bot spent quota or got a misleading success: status=%d claude=%d body=%s", out.Code, claude.Load(), out.Body.String())
		}
	})
}

func TestBotConcurrencyCapEndToEnd(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var claude atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claude.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(func() { unblock(); upstream.Close() })
	f := testClaudeConfig(t)
	f.AccountPools["shared"] = accountPoolDefinition{
		Profiles: []string{"first", "second"}, StickySeconds: 90,
		MaxConcurrentPerProfile: 4, MaxBotConcurrentPerProfile: 1,
	}
	cfg := compileFixture(t, f)
	p := cfg.Providers["endpoint"]
	p.Usage = usageDefinition{Mode: "api", PollIntervalSeconds: 60}
	p.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = p
	seedTestCredentials(t, cfg)
	s := testProxy(t, cfg)
	seedAllSnapshots(s, 10)

	bot := map[string]string{"X-Gateway-Workload": "reviewer-bot", "User-Agent": "claude-cli/2.1.341 (external, cli)"}
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 4)
	fire := func(headers map[string]string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- sendTestRequestWithHeaders(s, plainTestRequest, headers, false)
		}()
	}
	fire(bot)
	fire(bot)
	// Wait for both bot requests to pin one account each upstream.
	deadline := time.Now().Add(5 * time.Second)
	for claude.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if claude.Load() != 2 {
		t.Fatalf("bot requests did not reach upstream: calls=%d", claude.Load())
	}
	// A third concurrent bot is refused retryable: every account is at the
	// bot cap and no extra upstream call is made for it.
	out := sendTestRequestWithHeaders(s, plainTestRequest, bot, false)
	if out.Code != http.StatusTooManyRequests {
		t.Fatalf("third bot status=%d body=%s", out.Code, out.Body.String())
	}
	if claude.Load() != 2 {
		t.Fatalf("rejected bot burned an upstream call: claude=%d", claude.Load())
	}
	// Interactive traffic still fits under the global cap.
	fire(map[string]string{"User-Agent": "claude-cli/2.1.341 (external, cli)"})
	deadline = time.Now().Add(5 * time.Second)
	for claude.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if claude.Load() != 3 {
		t.Fatalf("interactive request blocked by bot cap: claude=%d", claude.Load())
	}
	unblock()
	wg.Wait()
	close(results)
	interactive := 0
	for res := range results {
		if res.Code == http.StatusOK {
			interactive++
		}
	}
	if interactive != 3 {
		t.Fatalf("expected the two bots and one interactive request to complete 200; body sample collected")
	}
	if len(s.claudeAccountInFlight) != 0 || len(s.claudeAccountBotInFlight) != 0 {
		t.Fatalf("in-flight counters leaked: %v %v", s.claudeAccountInFlight, s.claudeAccountBotInFlight)
	}
}

// Claude Code /loop scheduled tasks inside an interactive session send
// X-Gateway-Workload: interactive while carrying the workload/cron user agent.
// The explicit interactive tag wins; the UA heuristic only applies when the
// workload header is unset.
func TestInteractiveWorkloadWithCronUserAgentIsNotBot(t *testing.T) {
	cronUA := "claude-cli/2.1.340 (external, cli, workload/cron)"

	t.Run("unit classification", func(t *testing.T) {
		interactive := httptest.NewRequest("POST", "/v1/messages", nil)
		interactive.Header.Set("X-Gateway-Workload", "interactive")
		interactive.Header.Set("User-Agent", cronUA)
		if isAutomatedBotRequest(interactive) {
			t.Fatal("explicit interactive workload classified as bot")
		}
		untagged := httptest.NewRequest("POST", "/v1/messages", nil)
		untagged.Header.Set("User-Agent", cronUA)
		if !isAutomatedBotRequest(untagged) {
			t.Fatal("untagged workload/cron user agent no longer classified as bot")
		}
	})

	t.Run("interactive cron loop still routes to anthropic over the bot budget cap", func(t *testing.T) {
		s, claude, backup := botGuardrailHTTPFixture(t, accountPoolDefinition{
			Profiles: []string{"first", "second"}, StickySeconds: 90, BotMaxFiveHourPct: 50,
		}, true)
		seedAllSnapshots(s, 55)
		out := sendTestRequestWithHeaders(s, plainTestRequest,
			map[string]string{"X-Gateway-Workload": "interactive", "User-Agent": cronUA}, false)
		if out.Code != http.StatusOK || claude.Load() != 1 || backup.Load() != 0 {
			t.Fatalf("interactive status=%d claude=%d backup=%d body=%s", out.Code, claude.Load(), backup.Load(), out.Body.String())
		}
		// The same UA without the interactive tag stays a bot and cascades.
		out = sendTestRequestWithHeaders(s, plainTestRequest, map[string]string{"User-Agent": cronUA}, false)
		if out.Code != http.StatusOK || backup.Load() != 1 || claude.Load() != 1 {
			t.Fatalf("bot status=%d claude=%d backup=%d body=%s", out.Code, claude.Load(), backup.Load(), out.Body.String())
		}
	})
}

// An openai-chat candidate that cannot preserve a request fails locally in
// buildAttemptBody; with later candidates the request falls through instead of
// returning 400, and zero bytes reach the incompatible provider.
func TestOpenAICompatErrorFallsThroughToAnthropicCandidate(t *testing.T) {
	fixture := func(t *testing.T, withAnthropicLeg bool) (*proxyServer, *atomic.Int32, *atomic.Int32) {
		var openai, anthropic atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/chat/completions":
				openai.Add(1)
			case "/anthropic":
				anthropic.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
		}))
		t.Cleanup(upstream.Close)
		f := testConfig(upstream.URL, "openai-chat-completions")
		steps := []chainStep{{Model: "model"}}
		if withAnthropicLeg {
			f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, MessagesPath: "/anthropic", Billing: "local", Auth: authDefinition{Type: "none"}}
			m := f.Models["model"]
			m.Provider, m.Upstream, m.SupportsImages = "backup", "backup-model", false
			f.Models["backup"] = m
			steps = append(steps, chainStep{Model: "backup"})
		}
		f.Chains["main"] = chainDefinition{Steps: steps}
		cfg := compileFixture(t, f)
		return testProxy(t, cfg), &openai, &anthropic
	}
	body, _ := json.Marshal(imageHistoryPayload())

	t.Run("incompatible openai leg skipped, anthropic leg answers 200", func(t *testing.T) {
		s, openai, anthropic := fixture(t, true)
		out := sendTestRequest(s, string(body))
		if out.Code != http.StatusOK || anthropic.Load() != 1 {
			t.Fatalf("status=%d openai=%d anthropic=%d body=%s", out.Code, openai.Load(), anthropic.Load(), out.Body.String())
		}
		if openai.Load() != 0 {
			t.Fatalf("incompatible route spent %d upstream calls", openai.Load())
		}
	})

	t.Run("sole incompatible candidate still returns 400", func(t *testing.T) {
		s, openai, _ := fixture(t, false)
		out := sendTestRequest(s, string(body))
		if out.Code != http.StatusBadRequest || !strings.Contains(out.Body.String(), "OpenAI route cannot preserve non-text tool results") {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		if openai.Load() != 0 {
			t.Fatalf("incompatible route spent %d upstream calls", openai.Load())
		}
	})
}
