package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// scopedTracker counts upstream calls keyed by the synthetic profile token.
type scopedTracker struct {
	mu    sync.Mutex
	calls map[string]int
}

func (tr *scopedTracker) count(name string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.calls[name]
}

// newScopedFixture builds two Claude pools sharing profile "second" plus a
// non-Claude backup leg, and counts upstream calls per bearer token.
func newScopedFixture(t *testing.T, secondRateLimited bool) (*proxyServer, *scopedTracker, *atomic.Int32) {
	t.Helper()
	tracker := &scopedTracker{calls: map[string]int{}}
	var backup atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/oauth/usage" {
			io.WriteString(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":10}}`)
			return
		}
		if r.URL.Path == "/backup" {
			backup.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, testMessageResponse)
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat-test-")
		tracker.mu.Lock()
		tracker.calls[token]++
		tracker.mu.Unlock()
		if secondRateLimited && token == "second" {
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"quota exceeded"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(upstream.Close)

	f := testClaudeConfig(t)
	f.AccountPools = map[string]accountPoolDefinition{
		"personal":   {Profiles: []string{"first", "second"}, StickySeconds: 90},
		"automation": {Profiles: []string{"second"}, StickySeconds: 90},
	}
	p := f.Providers["endpoint"]
	p.Auth = authDefinition{Type: "claude-profile-pool", Pool: "personal"}
	f.Providers["endpoint"] = p
	f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, MessagesPath: "/backup", Billing: "local", Auth: authDefinition{Type: "none"}}
	f.Models["backupmodel"] = modelDefinition{Provider: "backup", Upstream: "backup-model", ContextWindow: 1000000, SupportsTools: true}
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "backupmodel"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
	cfg := compileFixture(t, f)
	ep := cfg.Providers["endpoint"]
	ep.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = ep
	seedTestCredentials(t, cfg)
	return testProxy(t, cfg), tracker, &backup
}

func scopedRequest(s *proxyServer, sc scopedListenerDefinition, path, payload, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(payload))
	r.RemoteAddr = remoteAddr
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.scopedListenerHandler(sc).ServeHTTP(w, r)
	return w
}

func TestScopedListenerIsolatesClaudePool(t *testing.T) {
	sc := scopedListenerDefinition{Listen: "127.0.0.1:48106", AccountPool: "automation", Usage: "automation"}
	body := `{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`

	t.Run("only scoped pool profile is served", func(t *testing.T) {
		s, tracker, _ := newScopedFixture(t, false)
		out := scopedRequest(s, sc, "/v1/messages", body, "127.0.0.1:5555", nil)
		if out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		if got := out.Header().Get("X-Proxy-Usage"); got != "automation" {
			t.Fatalf("X-Proxy-Usage=%q", got)
		}
		if tracker.count("second") != 1 || tracker.count("first") != 0 {
			t.Fatalf("scoped call spread outside pool: %v", tracker.calls)
		}
	})

	t.Run("quota exhaustion cascades to non-Claude leg, never the other pool", func(t *testing.T) {
		s, tracker, backup := newScopedFixture(t, true)
		out := scopedRequest(s, sc, "/v1/messages", body, "127.0.0.1:5555", nil)
		if out.Code != http.StatusOK || backup.Load() != 1 {
			t.Fatalf("status=%d backup=%d body=%s", out.Code, backup.Load(), out.Body.String())
		}
		if tracker.count("first") != 0 {
			t.Fatalf("scoped request inherited headroom from foreign pool: %v", tracker.calls)
		}
	})

	t.Run("count_tokens is confined to the scoped pool", func(t *testing.T) {
		s, tracker, _ := newScopedFixture(t, false)
		out := scopedRequest(s, sc, "/v1/messages/count_tokens", body, "127.0.0.1:5555", nil)
		if out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		if tracker.count("first") != 0 {
			t.Fatalf("count_tokens touched foreign profile: %v", tracker.calls)
		}
	})

	t.Run("main listener still uses the unscoped pool", func(t *testing.T) {
		s, tracker, _ := newScopedFixture(t, false)
		out := sendTestRequest(s, body)
		if out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		if tracker.count("first") != 1 {
			t.Fatalf("cfg.Models mutated by scoping: %v", tracker.calls)
		}
	})

	t.Run("remote callers must authenticate with the shared token", func(t *testing.T) {
		s, tracker, _ := newScopedFixture(t, false)
		s.cfg.RemoteTokenFile = filepath.Join(t.TempDir(), "token")
		s.remoteToken = "synthetic-shared-token"
		out := scopedRequest(s, sc, "/v1/messages", body, "10.0.0.5:4000", nil)
		if out.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated remote caller got %d", out.Code)
		}
		out = scopedRequest(s, sc, "/v1/messages", body, "10.0.0.5:4000", map[string]string{"X-Proxy-Token": "synthetic-shared-token"})
		if out.Code != http.StatusOK || tracker.count("second") != 1 {
			t.Fatalf("authenticated remote caller status=%d calls=%v", out.Code, tracker.calls)
		}
	})
}

// paidFallbackFixture builds an unmetered primary (blockable via
// markProviderBlocked) cascading to an env-keyed metered fallback, and counts
// calls reaching the paid provider.
func paidFallbackFixture(t *testing.T, denyBots bool) (*proxyServer, *atomic.Int32) {
	t.Helper()
	var paidCalls atomic.Int32
	paid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paidCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(paid.Close)
	f := testConfig("http://127.0.0.1:1", "anthropic")
	f.DenyPaidFallbackForBots = denyBots
	f.Providers["paid"] = providerDefinition{Protocol: "anthropic", BaseURL: "https://paid.example", Billing: "metered", Auth: authDefinition{Type: "env", Name: "PORTABLE_PAID_KEY"}}
	m := f.Models["model"]
	m.Provider = "paid"
	f.Models["paid"] = m
	f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "model"}, {Model: "paid"}}, AllowPaidFallback: true, PaidFallbackOn: []string{"quota-exhausted", "route-unavailable"}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
	t.Setenv("PORTABLE_PAID_KEY", "test-token")
	cfg := compileFixture(t, f)
	q := cfg.Providers["paid"]
	q.BaseURL = paid.URL
	cfg.Providers["paid"] = q
	s := testProxy(t, cfg)
	s.markProviderBlocked("endpoint", "ollama_usage_weekly_exhausted", time.Minute)
	return s, &paidCalls
}

func TestDenyPaidFallbackForBotsAndScopedListener(t *testing.T) {
	body := `{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`

	t.Run("interactive request still reaches metered fallback", func(t *testing.T) {
		s, paid := paidFallbackFixture(t, true)
		out := sendTestRequestWithHeaders(s, body, map[string]string{"User-Agent": "claude-cli/2.1.341 (external, cli)"}, false)
		if out.Code != http.StatusOK || paid.Load() != 1 {
			t.Fatalf("status=%d paid=%d body=%s", out.Code, paid.Load(), out.Body.String())
		}
	})

	t.Run("bot request never spends metered provider", func(t *testing.T) {
		for _, headers := range []map[string]string{
			{"User-Agent": "claude-cli/2.1.341 (external, cli)", "X-Gateway-Workload": "reviewer-bot"},
			{"User-Agent": "claude-cli/2.1.341 workload/cron"},
		} {
			s, paid := paidFallbackFixture(t, true)
			out := sendTestRequestWithHeaders(s, body, headers, false)
			if paid.Load() != 0 {
				t.Fatalf("bot request spent %d metered calls headers=%v", paid.Load(), headers)
			}
			if out.Code == http.StatusOK {
				t.Fatalf("bot request served after suppressing paid fallback: %d", out.Code)
			}
		}
	})

	t.Run("scoped listener denyPaidFallback blocks untagged traffic too", func(t *testing.T) {
		s, paid := paidFallbackFixture(t, false)
		sc := scopedListenerDefinition{Listen: "127.0.0.1:48106", AccountPool: "automation", Usage: "automation", DenyPaidFallback: true}
		out := scopedRequest(s, sc, "/v1/messages", body, "127.0.0.1:5555", nil)
		if paid.Load() != 0 {
			t.Fatalf("scoped listener spent %d metered calls", paid.Load())
		}
		if out.Code == http.StatusOK {
			t.Fatalf("untagged scoped request served after suppressing paid fallback: %d", out.Code)
		}
	})
}

func TestScopedListenerConfigValidation(t *testing.T) {
	base := func() fileConfig {
		f := testConfig("http://127.0.0.1:1", "anthropic")
		f.Profiles = map[string]profileDefinition{"a": {Command: []string{"claude"}, ConfigDir: filepath.Join(t.TempDir(), "a")}}
		f.AccountPools = map[string]accountPoolDefinition{"automation": {Profiles: []string{"a"}}}
		return f
	}
	reject := []struct {
		name string
		edit func(*fileConfig)
	}{
		{"unknown-pool", func(f *fileConfig) {
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48106", AccountPool: "missing"}}
		}},
		{"empty-pool", func(f *fileConfig) {
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48106"}}
		}},
		{"collide-listen", func(f *fileConfig) {
			f.ScopedListeners = []scopedListenerDefinition{{Listen: f.Listen, AccountPool: "automation"}}
		}},
		{"collide-alsoListen", func(f *fileConfig) {
			f.AlsoListen = []string{"127.0.0.1:48106"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48106", AccountPool: "automation"}}
		}},
		{"collide-rigListen", func(f *fileConfig) {
			f.RigListen = "127.0.0.1:48106"
			f.RigModels = map[string]string{"rig-test": "test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48106", AccountPool: "automation"}}
		}},
		{"collide-scoped", func(f *fileConfig) {
			f.ScopedListeners = []scopedListenerDefinition{
				{Listen: "127.0.0.1:48106", AccountPool: "automation"},
				{Listen: "127.0.0.1:48106", AccountPool: "automation"},
			}
		}},
		{"non-loopback", func(f *fileConfig) {
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "0.0.0.0:48106", AccountPool: "automation"}}
		}},
		{"invalid-usage", func(f *fileConfig) {
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48106", AccountPool: "automation", Usage: "bad label!"}}
		}},
	}
	for _, tc := range reject {
		t.Run(tc.name, func(t *testing.T) {
			f := base()
			tc.edit(&f)
			raw, _ := json.Marshal(f)
			if _, err := decodeFileConfig(filepath.Join(t.TempDir(), "config.json"), raw); err == nil {
				t.Fatal("invalid scopedListeners config accepted")
			}
		})
	}
	t.Run("non-loopback allowed with flag", func(t *testing.T) {
		f := base()
		f.AllowNonLoopbackListen = true
		f.ScopedListeners = []scopedListenerDefinition{{Listen: "0.0.0.0:48106", AccountPool: "automation", Usage: "automation"}}
		raw, _ := json.Marshal(f)
		cfg, err := decodeFileConfig(filepath.Join(t.TempDir(), "config.json"), raw)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.ScopedListeners) != 1 || cfg.ScopedListeners[0].AccountPool != "automation" {
			t.Fatalf("scoped listener not carried into compiled config: %+v", cfg.ScopedListeners)
		}
	})
}

func TestScopedListenerDefaultWorkload(t *testing.T) {
	sc := scopedListenerDefinition{Listen: "127.0.0.1:48109", AccountPool: "automation", Usage: "rig-well", Workload: "rig-well"}
	body := `{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`

	t.Run("untagged request inherits the listener workload", func(t *testing.T) {
		s, tracker, _ := newScopedFixture(t, false)
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		w := httptest.NewRecorder()
		s.scopedListenerHandler(sc).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		// The header map is shared down the chain, so the post-serve value is
		// exactly what attribution and guardrail readers observed.
		if got := requestUsageAttribution(r).Workload; got != "rig-well" {
			t.Fatalf("attribution workload=%q, want rig-well", got)
		}
		if isAutomatedBotRequest(r) {
			t.Fatal("rig workload must not fall under bot guardrails")
		}
		_ = tracker
	})

	t.Run("explicit client workload always wins", func(t *testing.T) {
		s, _, _ := newScopedFixture(t, false)
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("X-Gateway-Workload", "token-zero")
		w := httptest.NewRecorder()
		s.scopedListenerHandler(sc).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if got := requestUsageAttribution(r).Workload; got != "token-zero" {
			t.Fatalf("attribution workload=%q, want token-zero", got)
		}
	})

	t.Run("listener without a workload default leaves traffic unclassified", func(t *testing.T) {
		s, _, _ := newScopedFixture(t, false)
		plain := scopedListenerDefinition{Listen: "127.0.0.1:48106", AccountPool: "automation", Usage: "automation"}
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		w := httptest.NewRecorder()
		s.scopedListenerHandler(plain).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if got := requestUsageAttribution(r).Workload; got != "unclassified" {
			t.Fatalf("attribution workload=%q, want unclassified", got)
		}
	})

	t.Run("rig-path listener also inherits the workload default", func(t *testing.T) {
		s, _, _ := newScopedFixture(t, false)
		rig := scopedListenerDefinition{Listen: "127.0.0.1:48109", AccountPool: "automation", Usage: "rig-well", Workload: "rig-well", Rig: true}
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		w := httptest.NewRecorder()
		s.scopedListenerHandler(rig).ServeHTTP(w, r)
		// The fixture configures no RigModels, so the rig handler 404s — the
		// injection happens at the shared dispatch before that branch.
		if got := requestUsageAttribution(r).Workload; got != "rig-well" {
			t.Fatalf("rig-path attribution workload=%q, want rig-well", got)
		}
	})
}

func TestScopedListenerWorkloadValidation(t *testing.T) {
	f := testClaudeConfig(t)
	f.ScopedListeners = []scopedListenerDefinition{
		{Listen: "127.0.0.1:48109", AccountPool: "shared", Workload: "rig well"},
	}
	decode := func() error {
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		_, err = decodeFileConfig(filepath.Join(t.TempDir(), "config.json"), b)
		return err
	}
	if err := decode(); err == nil || !strings.Contains(err.Error(), "workload") {
		t.Fatalf("space in workload label must fail validation, got %v", err)
	}
	f.ScopedListeners[0].Workload = "rig-well"
	if err := decode(); err != nil {
		t.Fatalf("valid workload label rejected: %v", err)
	}
}
