package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Synthetic RFC 5737 exits only; no real exit IPs or account names in fixtures.
const (
	egressIPAlpha   = "198.51.100.10"
	egressIPBeta    = "203.0.113.20"
	egressIPForeign = "198.51.100.99"
)

func egressFileConfig(t *testing.T, upstreamURL string, guard *egressGuardConfig) fileConfig {
	f := testConfig(upstreamURL, "anthropic")
	p := f.Providers["endpoint"]
	p.Billing = "metered"
	p.Auth = authDefinition{Type: "env", Name: "SYNTHETIC_TEST_KEY"}
	f.Providers["endpoint"] = p
	f.EgressGuard = guard
	return f
}

func compileEgressConfig(t *testing.T, upstreamURL string, guard *egressGuardConfig) config {
	t.Helper()
	return compileFixture(t, egressFileConfig(t, upstreamURL, guard))
}

func TestEgressGuardConfigValidation(t *testing.T) {
	valid := func() *egressGuardConfig {
		return &egressGuardConfig{
			Enabled:            true,
			AllowedIPv4s:       []string{egressIPAlpha, egressIPBeta},
			ProtectedProviders: []string{"endpoint"},
			ProbeURLs:          []string{"https://witness.example.test/cdn-cgi/trace"},
			RecoverySuccesses:  2,
		}
	}
	cases := []struct {
		name string
		edit func(*egressGuardConfig)
	}{
		{"empty-allowlist", func(g *egressGuardConfig) { g.AllowedIPv4s = nil }},
		{"ipv6-allowlist", func(g *egressGuardConfig) { g.AllowedIPv4s = []string{"2001:db8::1"} }},
		{"cidr-allowlist", func(g *egressGuardConfig) { g.AllowedIPv4s = []string{"198.51.100.0/24"} }},
		{"port-allowlist", func(g *egressGuardConfig) { g.AllowedIPv4s = []string{"198.51.100.10:443"} }},
		{"http-probe", func(g *egressGuardConfig) { g.ProbeURLs = []string{"http://witness.example.test/ip"} }},
		{"hostless-probe", func(g *egressGuardConfig) { g.ProbeURLs = []string{"https:///trace"} }},
		{"unknown-provider", func(g *egressGuardConfig) { g.ProtectedProviders = []string{"missing"} }},
		{"interval-high", func(g *egressGuardConfig) { g.ProbeIntervalSeconds = 301 }},
		{"timeout-high", func(g *egressGuardConfig) { g.ProbeTimeoutSeconds = 31 }},
		{"evidence-below-interval", func(g *egressGuardConfig) {
			g.ProbeIntervalSeconds = 10
			g.MaxEvidenceAgeSeconds = 5
		}},
		{"recovery-high", func(g *egressGuardConfig) { g.RecoverySuccesses = 11 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guard := valid()
			tc.edit(guard)
			f := egressFileConfig(t, "https://api.anthropic.com", guard)
			b, _ := json.Marshal(f)
			if _, e := decodeFileConfig("/tmp/egress-config.json", b); e == nil {
				t.Fatal("invalid egressGuard config accepted")
			}
		})
	}
}

func TestEgressGuardConfigDefaults(t *testing.T) {
	f := testConfig("https://api.anthropic.com", "anthropic")
	p := f.Providers["endpoint"]
	p.Billing = "metered"
	p.Auth = authDefinition{Type: "env", Name: "SYNTHETIC_TEST_KEY"}
	f.Providers["anthropic"] = p
	delete(f.Providers, "endpoint")
	m := f.Models["model"]
	m.Provider = "anthropic"
	f.Models["model"] = m
	f.EgressGuard = &egressGuardConfig{Enabled: true, AllowedIPv4s: []string{egressIPAlpha}}
	b, _ := json.Marshal(f)
	c, e := decodeFileConfig("/tmp/egress-config.json", b)
	if e != nil {
		t.Fatal(e)
	}
	g := c.EgressGuard
	if len(g.ProtectedProviders) != 1 || g.ProtectedProviders[0] != "anthropic" {
		t.Fatalf("protectedProviders = %v, want [anthropic] default", g.ProtectedProviders)
	}
	if len(g.ProbeURLs) != 2 || g.ProbeIntervalSeconds != 5 || g.ProbeTimeoutSeconds != 3 ||
		g.MaxEvidenceAgeSeconds != 15 || g.RecoverySuccesses != 2 {
		t.Fatalf("defaults = %+v", g)
	}
}

func TestEgressGuardDisabledIsNoOp(t *testing.T) {
	c := compileEgressConfig(t, "https://api.anthropic.com", &egressGuardConfig{
		Enabled:      false,
		AllowedIPv4s: []string{"not-an-ip"},
	})
	g := newEgressGuard(c.EgressGuard)
	if g.protects("endpoint") || g.check("endpoint") != nil {
		t.Fatal("disabled guard must be a complete no-op")
	}
}

type egressFixture struct {
	server        *proxyServer
	guard         *egressGuard
	anthropicHits *atomic.Int32
	glmHits       *atomic.Int32
	witnessStatus *atomic.Int32
	witnessBody   *atomic.Value
}

func newEgressFixture(t *testing.T) *egressFixture {
	t.Helper()
	var anthropicHits, glmHits atomic.Int32
	anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthropicHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
	}))
	t.Cleanup(anthropic.Close)
	glm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		glmHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
	}))
	t.Cleanup(glm.Close)
	var witnessStatus atomic.Int32
	witnessStatus.Store(http.StatusOK)
	var witnessBody atomic.Value
	witnessBody.Store("ip=" + egressIPAlpha + "\n")
	witness := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := witnessStatus.Load()
		if status != http.StatusOK {
			w.WriteHeader(int(status))
			return
		}
		_, _ = io.WriteString(w, witnessBody.Load().(string))
	}))
	t.Cleanup(witness.Close)
	server, err := newProxyServer(config{
		DefaultProvider: "anthropic",
		Providers: map[string]providerConfig{
			"anthropic": {BaseURL: anthropic.URL},
			"glm":       {BaseURL: glm.URL},
		},
		Models: map[string]modelConfig{
			"fable": {Provider: "anthropic", Upstream: "claude-fable-5"},
			"glm":   {Provider: "glm", Upstream: "glm-5"},
		},
		EgressGuard: egressGuardConfig{
			Enabled:               true,
			AllowedIPv4s:          []string{egressIPAlpha, egressIPBeta},
			ProtectedProviders:    []string{"anthropic"},
			ProbeURLs:             []string{witness.URL + "/cdn-cgi/trace"},
			ProbeIntervalSeconds:  5,
			ProbeTimeoutSeconds:   3,
			MaxEvidenceAgeSeconds: 15,
			RecoverySuccesses:     2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server.egressGuard.probeClient = witness.Client()
	return &egressFixture{server: server, guard: server.egressGuard,
		anthropicHits: &anthropicHits, glmHits: &glmHits,
		witnessStatus: &witnessStatus, witnessBody: &witnessBody}
}

func (fx *egressFixture) post(t *testing.T, model string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"max_tokens":8}`, model)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	fx.server.handler().ServeHTTP(recorder, req)
	return recorder
}

func (fx *egressFixture) makeHealthy(t *testing.T) {
	t.Helper()
	for i := 0; i < 2; i++ {
		fx.guard.probeOnce(context.Background())
	}
	if fx.guard.currentState() != egressStateHealthy {
		t.Fatalf("state = %s, want HEALTHY after %d probes", fx.guard.currentState(), 2)
	}
}

func assertEgressDenied(t *testing.T, recorder *httptest.ResponseRecorder, reason string) {
	t.Helper()
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s, want 503", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"EGRESS_UNVERIFIED"`) {
		t.Fatalf("body=%s, want EGRESS_UNVERIFIED error type", recorder.Body.String())
	}
	if reason != "" && recorder.Header().Get("X-Gateway-Egress-Reason") != reason {
		t.Fatalf("X-Gateway-Egress-Reason = %q, want %q", recorder.Header().Get("X-Gateway-Egress-Reason"), reason)
	}
}

func TestEgressGuardColdStartDeniesProtectedProvider(t *testing.T) {
	fx := newEgressFixture(t)
	recorder := fx.post(t, "fable")
	assertEgressDenied(t, recorder, "unverified")
	if fx.anthropicHits.Load() != 0 {
		t.Fatalf("anthropic upstream hits=%d, want 0", fx.anthropicHits.Load())
	}
	recorder = fx.post(t, "glm")
	if recorder.Code != http.StatusOK {
		t.Fatalf("unprotected glm status=%d body=%s, want 200", recorder.Code, recorder.Body.String())
	}
	if fx.glmHits.Load() != 1 {
		t.Fatalf("glm upstream hits=%d, want 1", fx.glmHits.Load())
	}
}

func TestEgressGuardRequiresConsecutiveSuccessesThenAllows(t *testing.T) {
	fx := newEgressFixture(t)
	fx.guard.probeOnce(context.Background())
	if fx.guard.currentState() == egressStateHealthy {
		t.Fatal("single probe must not verify the exit")
	}
	if recorder := fx.post(t, "fable"); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503 while VERIFYING", recorder.Code)
	}
	fx.guard.probeOnce(context.Background())
	if fx.guard.currentState() != egressStateHealthy {
		t.Fatalf("state=%s after 2 passes, want HEALTHY", fx.guard.currentState())
	}
	recorder := fx.post(t, "fable")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200 when HEALTHY", recorder.Code, recorder.Body.String())
	}
	if fx.anthropicHits.Load() != 1 {
		t.Fatalf("anthropic hits=%d, want 1", fx.anthropicHits.Load())
	}
}

func TestEgressGuardRecoveringStateStillFailsClosed(t *testing.T) {
	fx := newEgressFixture(t)
	fx.makeHealthy(t)
	fx.witnessBody.Store("ip=" + egressIPForeign + "\n")
	fx.guard.probeOnce(context.Background())
	assertEgressDenied(t, fx.post(t, "fable"), "unexpected_ip")

	fx.witnessBody.Store("ip=" + egressIPAlpha + "\n")
	fx.guard.probeOnce(context.Background())
	err := fx.guard.check("anthropic")
	denied, ok := err.(*egressUnverifiedError)
	if !ok {
		t.Fatalf("check error = %v, want egressUnverifiedError", err)
	}
	if denied.state != egressStateVerifying || denied.reason != "recovering" {
		t.Fatalf("state=%s reason=%q, want VERIFYING recovering", denied.state, denied.reason)
	}
	if denied.observedIP != egressIPAlpha {
		t.Fatalf("observedIP=%q, want approved %s", denied.observedIP, egressIPAlpha)
	}
	if recorder := fx.post(t, "fable"); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503 while recovering", recorder.Code)
	}
	if fx.anthropicHits.Load() != 0 {
		t.Fatalf("upstream hits=%d, want 0", fx.anthropicHits.Load())
	}

	fx.guard.probeOnce(context.Background())
	if fx.guard.check("anthropic") != nil || fx.guard.currentState() != egressStateHealthy {
		t.Fatalf("state=%s after 2 consecutive passes, want HEALTHY", fx.guard.currentState())
	}
}

func TestEgressGuardAcceptsPlainTextAndSecondAllowlistedIP(t *testing.T) {
	fx := newEgressFixture(t)
	fx.witnessBody.Store(egressIPBeta + "\n")
	fx.makeHealthy(t)
	if fx.guard.observedIPSnapshot() != egressIPBeta {
		t.Fatalf("observedIP = %q, want plain-text witness %s", fx.guard.observedIPSnapshot(), egressIPBeta)
	}
}

func TestEgressGuardApprovedExitChangeStaysHealthy(t *testing.T) {
	fx := newEgressFixture(t)
	fx.makeHealthy(t)
	fx.witnessBody.Store("ip=" + egressIPBeta + "\n")
	fx.guard.probeOnce(context.Background())
	if fx.guard.currentState() != egressStateHealthy || fx.guard.observedIPSnapshot() != egressIPBeta {
		t.Fatalf("state=%s observed=%q, want HEALTHY at %s", fx.guard.currentState(), fx.guard.observedIPSnapshot(), egressIPBeta)
	}
	if recorder := fx.post(t, "fable"); recorder.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200 after approved exit change", recorder.Code)
	}
}

func TestEgressGuardDenialReasons(t *testing.T) {
	setup := func(t *testing.T) *egressFixture {
		fx := newEgressFixture(t)
		fx.makeHealthy(t)
		return fx
	}
	t.Run("unexpected_ip", func(t *testing.T) {
		fx := setup(t)
		fx.witnessBody.Store("ip=" + egressIPForeign + "\n")
		fx.guard.probeOnce(context.Background())
		assertEgressDenied(t, fx.post(t, "fable"), "unexpected_ip")
		if fx.anthropicHits.Load() != 0 {
			t.Fatalf("upstream hits=%d, want 0", fx.anthropicHits.Load())
		}
	})
	t.Run("probe_failed", func(t *testing.T) {
		fx := setup(t)
		fx.witnessStatus.Store(http.StatusInternalServerError)
		fx.guard.probeOnce(context.Background())
		assertEgressDenied(t, fx.post(t, "fable"), "probe_failed")
		if fx.anthropicHits.Load() != 0 {
			t.Fatalf("upstream hits=%d, want 0", fx.anthropicHits.Load())
		}
	})
	t.Run("invalid_response", func(t *testing.T) {
		fx := setup(t)
		fx.witnessBody.Store("garbage-not-an-ip")
		fx.guard.probeOnce(context.Background())
		assertEgressDenied(t, fx.post(t, "fable"), "invalid_response")
		if fx.anthropicHits.Load() != 0 {
			t.Fatalf("upstream hits=%d, want 0", fx.anthropicHits.Load())
		}
	})
	t.Run("ipv6_witness", func(t *testing.T) {
		fx := setup(t)
		fx.witnessBody.Store("ip=2001:db8::1\n")
		fx.guard.probeOnce(context.Background())
		assertEgressDenied(t, fx.post(t, "fable"), "invalid_response")
		if fx.anthropicHits.Load() != 0 {
			t.Fatalf("upstream hits=%d, want 0", fx.anthropicHits.Load())
		}
	})
	t.Run("stale_evidence", func(t *testing.T) {
		fx := setup(t)
		now := time.Now()
		fx.guard.mu.Lock()
		fx.guard.clock = func() time.Time { return now }
		fx.guard.mu.Unlock()
		now = now.Add(time.Duration(fx.guard.cfg.MaxEvidenceAgeSeconds+5) * time.Second)
		assertEgressDenied(t, fx.post(t, "fable"), "stale_evidence")
		if fx.guard.currentState() == egressStateHealthy {
			t.Fatal("expired evidence must transition away from HEALTHY")
		}
		if fx.anthropicHits.Load() != 0 {
			t.Fatalf("upstream hits=%d, want 0", fx.anthropicHits.Load())
		}
	})
}

func TestEgressGuardKillsMidStream(t *testing.T) {
	var hits atomic.Int32
	streamDone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message_start\ndata: {}\n\n")
		flusher.Flush()
		<-r.Context().Done()
		close(streamDone)
	}))
	defer upstream.Close()
	var witnessBody atomic.Value
	witnessBody.Store("ip=" + egressIPAlpha + "\n")
	witness := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, witnessBody.Load().(string))
	}))
	defer witness.Close()
	server, err := newProxyServer(config{
		DefaultProvider: "anthropic",
		Providers:       map[string]providerConfig{"anthropic": {BaseURL: upstream.URL}},
		Models:          map[string]modelConfig{"fable": {Provider: "anthropic", Upstream: "claude-fable-5"}},
		EgressGuard: egressGuardConfig{
			Enabled:               true,
			AllowedIPv4s:          []string{egressIPAlpha},
			ProtectedProviders:    []string{"anthropic"},
			ProbeURLs:             []string{witness.URL},
			ProbeIntervalSeconds:  5,
			ProbeTimeoutSeconds:   3,
			MaxEvidenceAgeSeconds: 15,
			RecoverySuccesses:     2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server.egressGuard.probeClient = witness.Client()
	for i := 0; i < 2; i++ {
		server.egressGuard.probeOnce(context.Background())
	}
	if server.egressGuard.currentState() != egressStateHealthy {
		t.Fatalf("state=%s, want HEALTHY", server.egressGuard.currentState())
	}
	requestDone := make(chan int, 1)
	go func() {
		body := `{"model":"fable","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
		recorder := httptest.NewRecorder()
		server.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		requestDone <- recorder.Code
	}()
	deadline := time.After(10 * time.Second)
	for hits.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("upstream never saw the stream request")
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Exit flips to an unapproved address mid-stream.
	witnessBody.Store("ip=" + egressIPForeign + "\n")
	server.egressGuard.probeOnce(context.Background())
	if server.egressGuard.currentState() != egressStateBlocked {
		t.Fatalf("state=%s, want BLOCKED", server.egressGuard.currentState())
	}
	select {
	case <-streamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("active stream was not killed when egress dropped")
	}
	select {
	case <-requestDone:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy handler did not return after stream kill")
	}
}

func TestEgressGuardDialRefusesTCP6(t *testing.T) {
	fx := newEgressFixture(t)
	fx.makeHealthy(t)
	_, err := fx.guard.dialContext(context.Background(), "tcp6", "[2001:db8::1]:443")
	var egressErr *egressUnverifiedError
	if !errors.As(err, &egressErr) || egressErr.reason != "ipv6_disallowed" {
		t.Fatalf("err = %v, want egressUnverifiedError ipv6_disallowed", err)
	}
	if _, err := fx.guard.dialContext(context.Background(), "udp6", "[2001:db8::1]:443"); !errors.As(err, &egressErr) {
		t.Fatalf("udp6 err = %v, want egressUnverifiedError", err)
	}
}

func TestEgressGuardBlocksBackgroundAnthropicCalls(t *testing.T) {
	fx := newEgressFixture(t)
	fx.server.cfg.ClaudeUsage.Provider = "anthropic"
	fx.server.cfg.ClaudeUsage.RequestTimeoutMS = 1000
	// Unknown/unverified state blocks the usage reader before any request.
	if _, err := fx.server.fetchClaudeUsageSnapshot(context.Background(), "Bearer sk-ant-oat-test-synthetic", "profile"); err == nil {
		t.Fatal("fetchClaudeUsageSnapshot must fail while unverified")
	} else {
		var egressErr *egressUnverifiedError
		if !errors.As(err, &egressErr) {
			t.Fatalf("err = %v, want egressUnverifiedError", err)
		}
	}
	if fx.anthropicHits.Load() != 0 {
		t.Fatalf("upstream hits=%d, want 0", fx.anthropicHits.Load())
	}
	// Scheduled OAuth refresh must skip the helper spawn while blocked.
	var scheduled atomic.Int32
	fx.server.cfg.ClaudeUsage.OAuthRefreshEnabled = true
	fx.server.cfg.ClaudeUsage.OAuthRefreshInterval = 1
	fx.server.cfg.ClaudeUsage.OAuthRefreshTimeout = 5
	fx.server.claudeScheduledRunner = func(context.Context) error {
		scheduled.Add(1)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	go fx.server.monitorClaudeOAuthRefresh(ctx)
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond)
	if scheduled.Load() != 0 {
		t.Fatalf("scheduled refresh helper ran %d times while blocked, want 0", scheduled.Load())
	}
	// Credential refresh path returns the typed error instead of spawning.
	if err := fx.server.refreshProfileCredentials(context.Background(), claudeUsageProfile{Name: "acct", CredentialsService: "svc", CachePath: "/tmp/none.json"}); err == nil {
		t.Fatal("refreshProfileCredentials must fail while unverified")
	} else {
		var egressErr *egressUnverifiedError
		if !errors.As(err, &egressErr) {
			t.Fatalf("err = %v, want egressUnverifiedError", err)
		}
	}
}

func TestEgressGuardHealthAndStatusOKWhileBlocked(t *testing.T) {
	fx := newEgressFixture(t)
	fx.witnessBody.Store("ip=" + egressIPForeign + "\n")
	fx.guard.probeOnce(context.Background())
	if fx.guard.currentState() != egressStateBlocked {
		t.Fatalf("state=%s, want BLOCKED", fx.guard.currentState())
	}
	recorder := httptest.NewRecorder()
	fx.server.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/health", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("/health status=%d, want 200 while BLOCKED", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	fx.server.handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/status", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("/status status=%d, want 200 while BLOCKED", recorder.Code)
	}
	var status map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	guard, _ := status["egressGuard"].(map[string]any)
	if guard["state"] != egressStateBlocked || guard["reason"] != "unexpected_ip" {
		t.Fatalf("egressGuard = %v, want BLOCKED unexpected_ip", guard)
	}
}

func TestEgressGuardMonitorLoopSettlesHealthy(t *testing.T) {
	fx := newEgressFixture(t)
	fx.guard.cfg.ProbeIntervalSeconds = 1
	fx.guard.start()
	defer fx.guard.stop()
	deadline := time.Now().Add(5 * time.Second)
	for fx.guard.currentState() != egressStateHealthy {
		if time.Now().After(deadline) {
			t.Fatalf("state=%s, want HEALTHY after start burst", fx.guard.currentState())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pooledIdleTrackedConn registers a transport whose dial goes through the guard
// and leaves one keep-alive trackedConn sitting in the idle pool.
func pooledIdleTrackedConn(t *testing.T, guard *egressGuard, target *httptest.Server) *http.Transport {
	t.Helper()
	transport := &http.Transport{DialContext: guard.dialContext}
	t.Cleanup(transport.CloseIdleConnections)
	guard.registerTransport(transport)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("warm-up GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	guard.mu.Lock()
	pooled := len(guard.conns)
	guard.mu.Unlock()
	if pooled != 1 {
		t.Fatalf("tracked conns=%d, want 1 idle pooled conn", pooled)
	}
	return transport
}

func probeOnceWithTimeout(t *testing.T, guard *egressGuard) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		guard.probeOnce(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("probeOnce did not return within 2s: probable g.mu self-deadlock")
	}
}

func TestEgressGuardApprovedExitChangeWithIdlePooledConnDoesNotDeadlock(t *testing.T) {
	fx := newEgressFixture(t)
	fx.makeHealthy(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	pooledIdleTrackedConn(t, fx.guard, target)

	fx.witnessBody.Store("ip=" + egressIPBeta + "\n")
	probeOnceWithTimeout(t, fx.guard)
	if fx.guard.currentState() != egressStateHealthy || fx.guard.observedIPSnapshot() != egressIPBeta {
		t.Fatalf("state=%s observed=%q, want HEALTHY at %s",
			fx.guard.currentState(), fx.guard.observedIPSnapshot(), egressIPBeta)
	}
	client := &http.Client{Transport: &http.Transport{DialContext: fx.guard.dialContext}, Timeout: 5 * time.Second}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("follow-up GET after exit change: %v", err)
	}
	_ = resp.Body.Close()
}

func TestEgressGuardBlockTransitionWithIdlePooledConnDoesNotDeadlock(t *testing.T) {
	fx := newEgressFixture(t)
	fx.makeHealthy(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	pooledIdleTrackedConn(t, fx.guard, target)

	fx.witnessBody.Store("ip=" + egressIPForeign + "\n")
	probeOnceWithTimeout(t, fx.guard)
	if fx.guard.currentState() != egressStateBlocked {
		t.Fatalf("state=%s, want BLOCKED", fx.guard.currentState())
	}
	status := fx.guard.status()
	if status["state"] != egressStateBlocked || status["observedIP"] != egressIPForeign {
		t.Fatalf("status=%v, want BLOCKED at %s", status, egressIPForeign)
	}
}
