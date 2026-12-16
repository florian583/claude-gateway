package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func anthropicReply(tag string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"test","content":[{"type":"text","text":"` + tag + `"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}
}

// reloadFixture writes an anthropic-protocol config pointing "test" at
// upstream and returns the decoded config plus the config file path.
func reloadFixture(t *testing.T, upstream string) (config, string) {
	t.Helper()
	f := testConfig(upstream, "anthropic")
	path := filepath.Join(t.TempDir(), "config.json")
	body, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := decodeFileConfig(path, body)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, path
}

func rewriteConfig(t *testing.T, path string, upstream string) {
	t.Helper()
	f := testConfig(upstream, "anthropic")
	body, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func newTestReloader(t *testing.T, cfg config, path string) *reloadableProxy {
	t.Helper()
	server, err := newProxyServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r, err := newReloadableProxy(ctx, path, server)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		current := r.current.Load()
		current.server.egressGuard.stop()
		_ = current.server.closeClaudeAccountPins()
		current.server.events.close()
		current.server.usageHistory.close()
		current.server.metrics.close()
		for _, tr := range current.server.transports {
			tr.CloseIdleConnections()
		}
	})
	return r
}

func proxyRequest(t *testing.T, handler http.Handler) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	req.RemoteAddr = "127.0.0.1:43210"
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("proxy request failed status=%d body=%s", out.Code, out.Body.String())
	}
	return out
}

func reloadRequest(t *testing.T, handler http.Handler, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/reload", nil)
	req.RemoteAddr = remoteAddr
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	return out
}

func TestConfigHotReloadSwitchesUpstream(t *testing.T) {
	upstreamA := httptest.NewServer(anthropicReply("from-A"))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(anthropicReply("from-B"))
	defer upstreamB.Close()

	cfg, path := reloadFixture(t, upstreamA.URL)
	r := newTestReloader(t, cfg, path)
	handler := r.MainHandler()

	if body := proxyRequest(t, handler).Body.String(); !strings.Contains(body, "from-A") {
		t.Fatalf("before reload: %s", body)
	}
	rewriteConfig(t, path, upstreamB.URL)
	out := reloadRequest(t, handler, "127.0.0.1:43210")
	if out.Code != http.StatusOK {
		t.Fatalf("reload refused status=%d body=%s", out.Code, out.Body.String())
	}
	var result reloadResult
	if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || !result.Reloaded || result.ReloadCount != 1 {
		t.Fatalf("bad reload result: %v %s", err, out.Body.String())
	}
	if body := proxyRequest(t, handler).Body.String(); !strings.Contains(body, "from-B") {
		t.Fatalf("after reload: %s", body)
	}
	if r.current.Load().server.cfg.Providers["endpoint"].BaseURL != upstreamB.URL {
		t.Fatal("current runtime still points at upstream A")
	}
	status := r.reloadStatus()
	if status["count"] != int64(1) {
		t.Fatalf("reload status: %v", status)
	}
}

func TestConfigHotReloadRefusesInvalidJSON(t *testing.T) {
	upstreamA := httptest.NewServer(anthropicReply("from-A"))
	defer upstreamA.Close()
	cfg, path := reloadFixture(t, upstreamA.URL)
	r := newTestReloader(t, cfg, path)
	handler := r.MainHandler()

	if err := os.WriteFile(path, []byte(`{"version":`), 0600); err != nil {
		t.Fatal(err)
	}
	out := reloadRequest(t, handler, "127.0.0.1:43210")
	if out.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", out.Code, out.Body.String())
	}
	if r.reloadStatus()["lastError"] == nil {
		t.Fatal("lastError not recorded")
	}
	if body := proxyRequest(t, handler).Body.String(); !strings.Contains(body, "from-A") {
		t.Fatalf("old config must keep serving: %s", body)
	}
	if r.reloadCount.Load() != 0 {
		t.Fatal("reload count advanced on refused reload")
	}
}

func TestConfigHotReloadRefusesRestartFields(t *testing.T) {
	upstreamA := httptest.NewServer(anthropicReply("from-A"))
	defer upstreamA.Close()
	cfg, path := reloadFixture(t, upstreamA.URL)
	r := newTestReloader(t, cfg, path)
	handler := r.MainHandler()

	f := testConfig(upstreamA.URL, "anthropic")
	f.Listen = "127.0.0.1:59999"
	body, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	out := reloadRequest(t, handler, "127.0.0.1:43210")
	if out.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", out.Code, out.Body.String())
	}
	if !strings.Contains(out.Body.String(), "requires restart") {
		t.Fatalf("expected restart reason: %s", out.Body.String())
	}
	if body := proxyRequest(t, handler).Body.String(); !strings.Contains(body, "from-A") {
		t.Fatalf("old config must keep serving: %s", body)
	}
}

func TestConfigHotReloadRefusesNonLoopback(t *testing.T) {
	upstreamA := httptest.NewServer(anthropicReply("from-A"))
	defer upstreamA.Close()
	cfg, path := reloadFixture(t, upstreamA.URL)
	r := newTestReloader(t, cfg, path)
	out := reloadRequest(t, r.MainHandler(), "10.0.0.5:43210")
	if out.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%s", out.Code, out.Body.String())
	}
	if r.reloadCount.Load() != 0 {
		t.Fatal("remote caller triggered a reload")
	}
}

func TestConfigHotReloadCarriesUsageSnapshots(t *testing.T) {
	upstreamA := httptest.NewServer(anthropicReply("from-A"))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(anthropicReply("from-B"))
	defer upstreamB.Close()
	cfg, path := reloadFixture(t, upstreamA.URL)
	r := newTestReloader(t, cfg, path)

	prev := r.current.Load().server
	prev.claudeUse.mu.Lock()
	prev.claudeUse.snapshots["acct-neutral"] = claudeUsageSnapshot{}
	prev.claudeUse.workerHistory = map[string][]claudeUsageSnapshot{"acct-neutral": {{}}}
	prev.claudeUse.mu.Unlock()

	rewriteConfig(t, path, upstreamB.URL)
	if _, err := r.Reload(); err != nil {
		t.Fatal(err)
	}
	next := r.current.Load().server
	next.claudeUse.mu.Lock()
	defer next.claudeUse.mu.Unlock()
	if _, ok := next.claudeUse.snapshots["acct-neutral"]; !ok {
		t.Fatal("claudeUse.snapshots not carried across reload")
	}
	if len(next.claudeUse.workerHistory["acct-neutral"]) != 1 {
		t.Fatal("claudeUse.workerHistory not carried across reload")
	}
}

func TestConfigHotReloadConcurrentRequests(t *testing.T) {
	upstreamA := httptest.NewServer(anthropicReply("from-A"))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(anthropicReply("from-B"))
	defer upstreamB.Close()
	cfg, path := reloadFixture(t, upstreamA.URL)
	r := newTestReloader(t, cfg, path)
	handler := r.MainHandler()

	rewriteConfig(t, path, upstreamB.URL)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/messages",
				strings.NewReader(`{"model":"test","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
			req.RemoteAddr = "127.0.0.1:43210"
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, req)
			if out.Code != http.StatusOK {
				errs <- nil
			}
			body := out.Body.String()
			if !strings.Contains(body, "from-A") && !strings.Contains(body, "from-B") {
				errs <- nil
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := r.Reload(); err != nil {
			errs <- err
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if body := proxyRequest(t, handler).Body.String(); !strings.Contains(body, "from-B") {
		t.Fatalf("after reload: %s", body)
	}
}

func TestConfigHotReloadFileWatcher(t *testing.T) {
	old := configWatchInterval
	configWatchInterval = 25 * time.Millisecond
	t.Cleanup(func() { configWatchInterval = old })

	upstreamA := httptest.NewServer(anthropicReply("from-A"))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(anthropicReply("from-B"))
	defer upstreamB.Close()
	cfg, path := reloadFixture(t, upstreamA.URL)
	r := newTestReloader(t, cfg, path)
	handler := r.MainHandler()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.watchConfigFile(ctx)

	rewriteConfig(t, path, upstreamB.URL)
	deadline := time.Now().Add(3 * time.Second)
	for r.reloadCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if r.reloadCount.Load() != 1 {
		t.Fatal("file watcher never reloaded the changed config")
	}
	if body := proxyRequest(t, handler).Body.String(); !strings.Contains(body, "from-B") {
		t.Fatalf("watcher reload did not switch upstream: %s", body)
	}
}

func TestConfigHotReloadRestartRequiredDiff(t *testing.T) {
	base, _ := reloadFixture(t, "http://127.0.0.1:9")
	if reason := restartRequiredDiff(base, base); reason != "" {
		t.Fatalf("identical config flagged: %s", reason)
	}
	changed := base
	changed.Listen = "127.0.0.1:1"
	if restartRequiredDiff(base, changed) == "" {
		t.Fatal("listen change must require restart")
	}
	changed = base
	changed.ScopedListeners = []scopedListenerDefinition{{Listen: "127.0.0.1:2", AccountPool: "p"}}
	if restartRequiredDiff(base, changed) == "" {
		t.Fatal("scoped listener change must require restart")
	}
	changed = base
	changed.Metrics.Path = filepath.Join(t.TempDir(), "other.jsonl")
	if restartRequiredDiff(base, changed) == "" {
		t.Fatal("metrics path change must require restart")
	}
	changed = base
	changed.Models = map[string]modelConfig{}
	if restartRequiredDiff(base, changed) != "" {
		t.Fatal("model table edits must stay hot-reloadable")
	}
}
