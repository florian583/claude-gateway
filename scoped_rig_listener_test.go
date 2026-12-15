package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const scopedRigBody = `{"model":"rig-test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`

var scopedRigListener = scopedListenerDefinition{Listen: "127.0.0.1:48108", AccountPool: "automation", Usage: "rig-well", DenyPaidFallback: true, Rig: true}

// newScopedRigFixture builds two Claude pools sharing profile "second", a rig
// model with one exact Claude step, a normal alias that falls back to a
// non-Claude leg, and counts upstream calls per bearer token.
func newScopedRigFixture(t *testing.T, secondRateLimited bool) (*proxyServer, *scopedTracker, *atomic.Int32) {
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
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"input_tokens":424242}`)
			return
		}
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
	f.Chains["rig-main"] = chainDefinition{Steps: []chainStep{{Model: "model"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
	f.Aliases["rig-test"] = "rig-main"
	f.Aliases["deepseek"] = "main"
	f.RigModels = map[string]string{"rig-test": "rig-test"}
	f.ScopedListeners = []scopedListenerDefinition{scopedRigListener}
	cfg := compileFixture(t, f)
	ep := cfg.Providers["endpoint"]
	ep.BaseURL = upstream.URL
	cfg.Providers["endpoint"] = ep
	seedTestCredentials(t, cfg)
	return testProxy(t, cfg), tracker, &backup
}

func scopedRigRequest(s *proxyServer, sc scopedListenerDefinition, method, path, payload string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(payload))
	r.RemoteAddr = "127.0.0.1:5555"
	w := httptest.NewRecorder()
	s.scopedListenerHandler(sc).ServeHTTP(w, r)
	return w
}

func TestScopedListenerHandlerSelectsRigSurface(t *testing.T) {
	s, _, _ := newScopedRigFixture(t, false)
	handler := s.scopedListenerHandler(scopedRigListener)
	serve := func(method, path, payload string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(payload))
		r.RemoteAddr = "127.0.0.1:5555"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if out := serve("POST", "/v1/messages", `{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`); out.Code == http.StatusOK {
		t.Fatalf("non-rig alias served through scopedListenerHandler: %s", out.Body.String())
	}
	if out := serve("GET", "/status", ""); out.Code != http.StatusNotFound {
		t.Fatalf("GET /status status=%d, want 404", out.Code)
	}
	out := serve("GET", "/routes", "")
	var routes struct {
		Usage string `json:"usage"`
	}
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &routes) != nil || routes.Usage != "rig-well" {
		t.Fatalf("GET /routes status=%d body=%s", out.Code, out.Body.String())
	}
}

func TestScopedRigListenerServesRigModelInsidePool(t *testing.T) {
	t.Run("rig model resolves the exact chain and only the pool profile is attempted", func(t *testing.T) {
		s, tracker, backup := newScopedRigFixture(t, false)
		out := scopedRigRequest(s, scopedRigListener, "POST", "/v1/messages", scopedRigBody)
		if out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		if got := out.Header().Get("X-Proxy-Usage"); got != "rig-well" {
			t.Fatalf("X-Proxy-Usage=%q", got)
		}
		if tracker.count("second") != 1 || tracker.count("first") != 0 || backup.Load() != 0 {
			t.Fatalf("rig call left the pool: calls=%v backup=%d", tracker.calls, backup.Load())
		}
	})

	t.Run("pool exhaustion fails instead of reaching a foreign profile or a non-Claude leg", func(t *testing.T) {
		s, tracker, backup := newScopedRigFixture(t, true)
		out := scopedRigRequest(s, scopedRigListener, "POST", "/v1/messages", scopedRigBody)
		if out.Code == http.StatusOK {
			t.Fatalf("rate-limited pool served a rig request: %s", out.Body.String())
		}
		if tracker.count("first") != 0 || backup.Load() != 0 {
			t.Fatalf("rig request escaped the pool: calls=%v backup=%d", tracker.calls, backup.Load())
		}
	})

	t.Run("count_tokens is confined to the pool", func(t *testing.T) {
		s, tracker, _ := newScopedRigFixture(t, false)
		out := scopedRigRequest(s, scopedRigListener, "POST", "/v1/messages/count_tokens", scopedRigBody)
		if out.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
		}
		var counted struct {
			InputTokens int `json:"input_tokens"`
		}
		if json.Unmarshal(out.Body.Bytes(), &counted) != nil || counted.InputTokens != 424242 {
			t.Fatalf("count_tokens did not serve the upstream pool response: %s", out.Body.String())
		}
		if tracker.count("second") != 1 || tracker.count("first") != 0 {
			t.Fatalf("count_tokens did not use exactly the scoped pool profile: %v", tracker.calls)
		}
	})

	t.Run("model outside rigModels is refused with zero upstream calls", func(t *testing.T) {
		s, tracker, backup := newScopedRigFixture(t, false)
		for _, model := range []string{"test", "deepseek", "claude-sonnet-5-5", "rig-main"} {
			body := `{"model":"` + model + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
			out := scopedRigRequest(s, scopedRigListener, "POST", "/v1/messages", body)
			if out.Code == http.StatusOK {
				t.Fatalf("model %q served on the scoped rig listener", model)
			}
		}
		if len(tracker.calls) != 0 || backup.Load() != 0 {
			t.Fatalf("refused models reached upstream: calls=%v backup=%d", tracker.calls, backup.Load())
		}
	})

	t.Run("only the rig surface is exposed", func(t *testing.T) {
		s, _, _ := newScopedRigFixture(t, false)
		for _, path := range []string{"/status", "/quota", "/v1/models", "/dashboard"} {
			if out := scopedRigRequest(s, scopedRigListener, "GET", path, ""); out.Code != http.StatusNotFound {
				t.Fatalf("GET %s status=%d, want 404", path, out.Code)
			}
		}
		if out := scopedRigRequest(s, scopedRigListener, "GET", "/health", ""); out.Code != http.StatusOK {
			t.Fatalf("GET /health status=%d", out.Code)
		}
		out := scopedRigRequest(s, scopedRigListener, "GET", "/routes", "")
		var routes struct {
			Usage  string                 `json:"usage"`
			Models map[string]modelConfig `json:"models"`
		}
		if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &routes) != nil || routes.Usage != "rig-well" || len(routes.Models) != 1 {
			t.Fatalf("GET /routes status=%d body=%s", out.Code, out.Body.String())
		}
	})
}

func TestScopedRigListenerKeepsOtherListenersUnchanged(t *testing.T) {
	t.Run("plain scoped listener still refuses rig models and serves normal aliases", func(t *testing.T) {
		s, tracker, _ := newScopedRigFixture(t, false)
		sc := scopedRigListener
		sc.Rig = false
		out := scopedRigRequest(s, sc, "POST", "/v1/messages", scopedRigBody)
		if out.Code == http.StatusOK {
			t.Fatalf("rig model served on a plain scoped listener: %s", out.Body.String())
		}
		out = scopedRigRequest(s, sc, "POST", "/v1/messages", `{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
		if out.Code != http.StatusOK || tracker.count("second") != 1 || tracker.count("first") != 0 {
			t.Fatalf("plain scoped listener changed: status=%d calls=%v", out.Code, tracker.calls)
		}
	})

	t.Run("plain rig listener still uses the default pool and the rig usage label", func(t *testing.T) {
		s, tracker, _ := newScopedRigFixture(t, false)
		w := httptest.NewRecorder()
		s.rigHandler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(scopedRigBody)))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if got := w.Header().Get("X-Proxy-Usage"); got != "rig" {
			t.Fatalf("X-Proxy-Usage=%q", got)
		}
		if tracker.count("first") != 1 {
			t.Fatalf("plain rig listener no longer uses the default pool: %v", tracker.calls)
		}
	})
}

func TestScopedRigListenerDeniesPaidFallback(t *testing.T) {
	// The rig chain compiler only admits exact routes, so the metered leg is
	// attached after compilation to prove the listener context denies it.
	run := func(deny bool) (int, int32) {
		s, paid := paidFallbackFixture(t, false)
		s.cfg.RigModels = map[string]string{"rig-test": "test"}
		sc := scopedListenerDefinition{Listen: "127.0.0.1:48108", AccountPool: "automation", Usage: "rig-well", DenyPaidFallback: deny, Rig: true}
		out := scopedRigRequest(s, sc, "POST", "/v1/messages", scopedRigBody)
		return out.Code, paid.Load()
	}
	if code, paid := run(false); code != http.StatusOK || paid != 1 {
		t.Fatalf("control: status=%d paid=%d, want the metered leg to serve", code, paid)
	}
	if code, paid := run(true); code == http.StatusOK || paid != 0 {
		t.Fatalf("denyPaidFallback: status=%d paid=%d, want no metered call", code, paid)
	}
}

func TestScopedRigListenerConfigValidation(t *testing.T) {
	base := func() fileConfig {
		f := testClaudeConfig(t)
		f.AccountPools["automation"] = accountPoolDefinition{Profiles: []string{"second"}}
		f.Chains["rig-main"] = chainDefinition{Steps: []chainStep{{Model: "model"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
		f.Aliases["rig-test"] = "rig-main"
		return f
	}
	decode := func(f fileConfig) (config, error) {
		raw, _ := json.Marshal(f)
		return decodeFileConfig(filepath.Join(t.TempDir(), "config.json"), raw)
	}
	reject := []struct {
		name string
		edit func(*fileConfig)
	}{
		{"rig-without-rigModels", func(f *fileConfig) {
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48108", AccountPool: "automation", Usage: "rig-well", Rig: true}}
		}},
		{"rig-without-usage", func(f *fileConfig) {
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48108", AccountPool: "automation", Rig: true}}
		}},
		{"rig-non-loopback", func(f *fileConfig) {
			f.AllowNonLoopbackListen = true
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "0.0.0.0:48108", AccountPool: "automation", Usage: "rig-well", Rig: true}}
		}},
		{"rig-duplicate-address", func(f *fileConfig) {
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{
				{Listen: "127.0.0.1:48108", AccountPool: "automation", Usage: "rig-well", Rig: true},
				{Listen: "127.0.0.1:48108", AccountPool: "automation", Usage: "rig-well", Rig: true},
			}
		}},
		{"rig-collides-rigListen", func(f *fileConfig) {
			f.RigListen = "127.0.0.1:48108"
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48108", AccountPool: "automation", Usage: "rig-well", Rig: true}}
		}},
		{"rig-collides-main-listen", func(f *fileConfig) {
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: f.Listen, AccountPool: "automation", Usage: "rig-well", Rig: true}}
		}},
		{"rig-unknown-pool", func(f *fileConfig) {
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48108", AccountPool: "missing", Usage: "rig-well", Rig: true}}
		}},
		{"rig-invalid-usage", func(f *fileConfig) {
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48108", AccountPool: "automation", Usage: "bad label!", Rig: true}}
		}},
		{"rig-rejects-non-claude-primary", func(f *fileConfig) {
			f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: "https://backup.example", Billing: "local", Auth: authDefinition{Type: "none"}}
			backup := f.Models["model"]
			backup.Provider = "backup"
			backup.Upstream = "backup-model"
			f.Models["backupmodel"] = backup
			f.Chains["rig-main"] = chainDefinition{Steps: []chainStep{{Model: "backupmodel"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{scopedRigListener}
		}},
		{"rig-rejects-non-claude-fallback", func(f *fileConfig) {
			f.Providers["backup"] = providerDefinition{Protocol: "anthropic", BaseURL: "https://backup.example", Billing: "local", Auth: authDefinition{Type: "none"}}
			opus := f.Models["model"]
			opus.Upstream = "claude-opus-5-5"
			f.Models["claude-opus-5-5"] = opus
			sonnet := f.Models["model"]
			sonnet.Provider = "backup"
			sonnet.Upstream = "claude-sonnet-5-5"
			f.Models["claude-sonnet-5-5"] = sonnet
			f.Chains["rig-exact-claude-opus-5"] = chainDefinition{Steps: []chainStep{{Model: "claude-opus-5-5"}, {Model: "claude-sonnet-5-5"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
			f.Aliases["rig-exact-claude-opus-5"] = "rig-exact-claude-opus-5"
			f.RigModels = map[string]string{"claude-opus-5": "rig-exact-claude-opus-5"}
			f.ScopedListeners = []scopedListenerDefinition{scopedRigListener}
		}},
		{"rigModels-with-only-a-plain-scoped-listener", func(f *fileConfig) {
			f.RigModels = map[string]string{"rig-test": "rig-test"}
			f.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:48108", AccountPool: "automation"}}
		}},
	}
	for _, tc := range reject {
		t.Run(tc.name, func(t *testing.T) {
			f := base()
			tc.edit(&f)
			if _, err := decode(f); err == nil {
				t.Fatal("invalid scoped rig config accepted")
			}
		})
	}
	t.Run("scoped rig listener alone satisfies rigModels", func(t *testing.T) {
		f := base()
		f.RigModels = map[string]string{"rig-test": "rig-test"}
		f.ScopedListeners = []scopedListenerDefinition{scopedRigListener}
		cfg, err := decode(f)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.ScopedListeners) != 1 || !cfg.ScopedListeners[0].Rig || cfg.RigListen != "" {
			t.Fatalf("scoped rig listener not carried into compiled config: %+v", cfg.ScopedListeners)
		}
	})
	t.Run("rig-exact Claude-only chains validate", func(t *testing.T) {
		f := base()
		opus := f.Models["model"]
		opus.Upstream = "claude-opus-5-5"
		f.Models["claude-opus-5-5"] = opus
		sonnet := f.Models["model"]
		sonnet.Upstream = "claude-sonnet-5-5"
		f.Models["claude-sonnet-5-5"] = sonnet
		f.Chains["rig-exact-claude-opus-5"] = chainDefinition{Steps: []chainStep{{Model: "claude-opus-5-5"}, {Model: "claude-sonnet-5-5"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
		f.Aliases["rig-exact-claude-opus-5"] = "rig-exact-claude-opus-5"
		f.Chains["rig-exact-claude-sonnet-5-5"] = chainDefinition{Steps: []chainStep{{Model: "claude-sonnet-5-5"}}, RequestTimeoutMS: 5000, FirstContentTimeoutMS: 2000}
		f.Aliases["rig-exact-claude-sonnet-5-5"] = "rig-exact-claude-sonnet-5-5"
		f.RigModels = map[string]string{
			"claude-opus-5":     "rig-exact-claude-opus-5",
			"claude-sonnet-5-5": "rig-exact-claude-sonnet-5-5",
		}
		f.ScopedListeners = []scopedListenerDefinition{scopedRigListener}
		cfg, err := decode(f)
		if err != nil {
			t.Fatal(err)
		}
		route := cfg.Models["rig-exact-claude-opus-5"]
		if route.Upstream != "claude-opus-5-5" || len(route.Fallbacks) != 1 || route.Fallbacks[0].Upstream != "claude-sonnet-5-5" {
			t.Fatalf("approved Opus-to-Sonnet rig route changed: %+v", route)
		}
		for _, leg := range append([]modelConfig{route}, route.Fallbacks...) {
			if cfg.Providers[leg.Provider].Variant != "claude-subscription" {
				t.Fatalf("rig-exact leg is not a Claude subscription leg: %+v", leg)
			}
		}
	})
	t.Run("plain rigListen beside a scoped rig listener", func(t *testing.T) {
		f := base()
		f.RigListen = "127.0.0.1:48105"
		f.RigModels = map[string]string{"rig-test": "rig-test"}
		f.ScopedListeners = []scopedListenerDefinition{scopedRigListener}
		if _, err := decode(f); err != nil {
			t.Fatal(err)
		}
	})
}
