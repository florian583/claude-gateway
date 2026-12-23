package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRigSubscriptionRequestPreservesCallerContract(t *testing.T) {
	cfg := compileFixture(t, testConfig("http://127.0.0.1:1", "anthropic"))
	provider := cfg.Providers["endpoint"]
	provider.Variant = "claude-subscription"
	cfg.Providers["endpoint"] = provider
	cfg.RigModels = map[string]string{"test": "test"}
	s := &proxyServer{cfg: cfg}
	raw := `{"model":"test","max_tokens":120,"system":[{"type":"text","text":"Return a short answer","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"Hello"}],"tools":[{"name":"answer","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"answer"},"metadata":{"user_id":"test-session"}}`
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(raw))
	req = req.WithContext(context.WithValue(req.Context(), rigEndpointContextKey{}, true))
	wire, payload, _, err := s.normalizeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	system, _ := payload["system"].([]any)
	if len(system) != 2 {
		t.Fatalf("missing subscription envelope: %v", system)
	}
	var original map[string]any
	json.Unmarshal([]byte(raw), &original)
	messages := payload["messages"].([]any)
	content := messages[0].(map[string]any)["content"].([]any)
	reminder := content[0].(map[string]any)
	if reminder["text"] != "<system-reminder>\nReturn a short answer\n</system-reminder>" {
		t.Fatal("caller instructions lost")
	}
	if reminder["cache_control"].(map[string]any)["ttl"] != "1h" {
		t.Fatal("cache missing")
	}
	for _, key := range []string{"max_tokens", "tools", "tool_choice"} {
		if !reflect.DeepEqual(payload[key], original[key]) {
			t.Fatalf("changed %s", key)
		}
	}
	if req.Header.Get("X-App") != "cli" {
		t.Fatal("missing protocol header")
	}
	var decoded map[string]any
	if json.Unmarshal(wire, &decoded) != nil || !reflect.DeepEqual(decoded, payload) {
		t.Fatal("wire payload differs")
	}
}

func TestRigCompatibilityIsolation(t *testing.T) {
	for _, rig := range []bool{false, true} {
		for _, variant := range []string{"claude-subscription", ""} {
			cfg := compileFixture(t, testConfig("http://127.0.0.1:1", "anthropic"))
			provider := cfg.Providers["endpoint"]
			provider.Variant = variant
			cfg.Providers["endpoint"] = provider
			if rig {
				cfg.RigModels = map[string]string{"test": "test"}
			}
			req := httptest.NewRequest("POST", "/v1/messages?existing=1", strings.NewReader(`{"model":"test","messages":[{"role":"user","content":"Hello"}],"max_tokens":32}`))
			if rig {
				req = req.WithContext(context.WithValue(req.Context(), rigEndpointContextKey{}, true))
			}
			_, payload, _, err := (&proxyServer{cfg: cfg}).normalizeRequest(req)
			if err != nil {
				t.Fatal(err)
			}
			adapted := rig && variant == "claude-subscription"
			if (payload["system"] != nil) != adapted {
				t.Fatalf("isolation rig=%v variant=%s", rig, variant)
			}
			if req.URL.Query().Get("existing") != "1" {
				t.Fatal("lost query")
			}
			if (req.URL.Query().Get("beta") == "true") != adapted {
				t.Fatal("beta scope")
			}
		}
	}
}

func TestRigModernSystemAndForcedTool(t *testing.T) {
	raw := `{"model":"claude-opus-5-5","system":[{"type":"text","text":"Caller instructions","cache_control":{"type":"ephemeral","ttl":"5m"}}],"messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":"Hi"},{"role":"user","content":"Continue"}],"max_tokens":128,"thinking":{"type":"adaptive"},"output_config":{"effort":"high","format":{"type":"json_schema"}},"tool_choice":{"type":"tool","name":"answer"}}`
	var payload map[string]any
	json.Unmarshal([]byte(raw), &payload)
	headers := http.Header{}
	changed, err := adaptRigClaudeRequest(payload, headers)
	if err != nil || !changed {
		t.Fatal(err)
	}
	messages := payload["messages"].([]any)
	if len(messages) != 4 || messages[1].(map[string]any)["role"] != "system" {
		t.Fatal("system placement")
	}
	block := messages[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	if block["text"] != "Caller instructions" || block["cache_control"].(map[string]any)["ttl"] != "5m" {
		t.Fatal("caller text/cache lost")
	}
	if payload["thinking"] != nil || payload["output_config"].(map[string]any)["effort"] != nil {
		t.Fatal("forced tool thinking retained")
	}
	if payload["output_config"].(map[string]any)["format"] == nil || payload["max_tokens"] != float64(128) || payload["fallbacks"] != nil {
		t.Fatal("caller contract changed")
	}
	before, _ := json.Marshal(payload)
	changed, err = adaptRigClaudeRequest(payload, headers)
	after, _ := json.Marshal(payload)
	if err != nil || changed || string(before) != string(after) {
		t.Fatal("adapter not idempotent")
	}
}

func TestRigCacheValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ttls    []string
		invalid bool
	}{
		{"ordered", []string{"1h", "5m"}, false},
		{"reversed", []string{"5m", "1h"}, true},
		{"too_many", []string{"1h", "1h", "1h", "1h", "1h"}, true},
		{"default_after_short", []string{"5m", ""}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := []any{}
			for _, ttl := range tc.ttls {
				cc := map[string]any{"type": "ephemeral"}
				if ttl != "" {
					cc["ttl"] = ttl
				}
				blocks = append(blocks, map[string]any{"type": "text", "text": "cache me", "cache_control": cc})
			}
			payload := map[string]any{"system": blocks}
			err := prepareRigCache(payload)
			if (err != nil) != tc.invalid {
				t.Fatalf("error %v", err)
			}
			if !tc.invalid {
				for _, block := range blocks {
					if block.(map[string]any)["cache_control"] == nil {
						t.Fatal("cache stripped")
					}
				}
			}
		})
	}
}

func TestRigInvalidSystemFailsWithoutDroppingInstructions(t *testing.T) {
	payload := map[string]any{"system": []any{map[string]any{"type": "image"}}, "messages": []any{map[string]any{"role": "user", "content": "Hello"}}}
	if _, err := adaptRigClaudeRequest(payload, http.Header{}); err == nil {
		t.Fatal("non-text system accepted")
	}
}

func TestRigClaudeVersionResolvesFromSymlink(t *testing.T) {
	previous := rigClaudeBinaryPath
	t.Cleanup(func() {
		rigClaudeBinaryPath = previous
		rigVersionCache.Lock()
		rigVersionCache.binaryPath, rigVersionCache.version, rigVersionCache.resolvedAt = "", "", time.Time{}
		rigVersionCache.Unlock()
	})
	dir := t.TempDir()
	target := filepath.Join(dir, "versions", "2.1.999")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "claude")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	rigClaudeBinaryPath = link
	if got := activeRigClaudeVersion(); got != "2.1.999" {
		t.Fatalf("expected resolved version 2.1.999, got %s", got)
	}
	rigClaudeBinaryPath = filepath.Join(dir, "missing-claude")
	if got := activeRigClaudeVersion(); got != defaultRigClaudeVersion {
		t.Fatalf("expected fallback %s, got %s", defaultRigClaudeVersion, got)
	}
	nonSemverTarget := filepath.Join(dir, "versions", "latest")
	if err := os.MkdirAll(nonSemverTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	nonSemver := filepath.Join(dir, "claude-latest")
	if err := os.Symlink(nonSemverTarget, nonSemver); err != nil {
		t.Fatal(err)
	}
	rigClaudeBinaryPath = nonSemver
	if got := activeRigClaudeVersion(); got != defaultRigClaudeVersion {
		t.Fatalf("expected fallback %s for non-semver basename, got %s", defaultRigClaudeVersion, got)
	}
}

func TestRigSessionAndCachePrefixStable(t *testing.T) {
	var first []byte
	var session string
	for i := 0; i < 2; i++ {
		var payload map[string]any
		json.Unmarshal([]byte(`{"model":"claude-sonnet-5-5","system":"Persistent instructions","messages":[{"role":"user","content":"Hello 🌍"}],"metadata":{"user_id":"synthetic-conversation"}}`), &payload)
		headers := http.Header{}
		if _, err := adaptRigClaudeRequest(payload, headers); err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(payload)
		if i == 0 {
			first = encoded
			session = headers.Get("X-Claude-Code-Session-Id")
		} else if string(encoded) != string(first) || headers.Get("X-Claude-Code-Session-Id") != session {
			t.Fatal("unstable cache prefix")
		}
		found := false
		for _, block := range rigCacheBlocks(payload) {
			if block["cache_control"] != nil {
				found = true
			}
		}
		if !found {
			t.Fatal("cache disabled")
		}
	}
}

func TestRigClaudeKeepsToolReferenceBlocks(t *testing.T) {
	raw := `{"model":"test","max_tokens":120,"system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":"hi"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"tool_reference","tool_name":"discovered"},{"type":"text","text":"ok"}]}]},{"role":"assistant","content":[{"type":"text","text":""},{"type":"text","text":"answer"}]}],"tools":[{"name":"answer","defer_loading":true,"input_schema":{"type":"object"}}],"metadata":{"user_id":"s"}}`
	build := func(variant string, rig bool) (map[string]any, map[string]any) {
		cfg := compileFixture(t, testConfig("http://127.0.0.1:1", "anthropic"))
		provider := cfg.Providers["endpoint"]
		provider.Variant = variant
		cfg.Providers["endpoint"] = provider
		cfg.Normalize.UnsupportedContentTypes = map[string]string{"tool_reference": "text"}
		if rig {
			cfg.RigModels = map[string]string{"test": "test"}
		}
		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(raw))
		if rig {
			req = req.WithContext(context.WithValue(req.Context(), rigEndpointContextKey{}, true))
		}
		wire, payload, _, err := (&proxyServer{cfg: cfg}).normalizeRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(wire, &decoded); err != nil {
			t.Fatal(err)
		}
		return payload, decoded
	}

	t.Run("rig+claude keeps tool_reference and defer_loading", func(t *testing.T) {
		payload, wire := build("claude-subscription", true)
		result := payload["messages"].([]any)[1].(map[string]any)["content"].([]any)[0].(map[string]any)
		inner := result["content"].([]any)[0].(map[string]any)
		if inner["type"] != "tool_reference" || inner["tool_name"] != "discovered" {
			t.Fatalf("tool_reference normalized away: %v", inner)
		}
		tool := payload["tools"].([]any)[0].(map[string]any)
		if tool["defer_loading"] != true {
			t.Fatal("defer_loading stripped")
		}
		if wire["system"] == nil {
			t.Fatal("rig envelope missing")
		}
	})

	t.Run("rig+claude still removes empty text blocks", func(t *testing.T) {
		payload, _ := build("claude-subscription", true)
		blocks := payload["messages"].([]any)[2].(map[string]any)["content"].([]any)
		if len(blocks) != 1 || blocks[0].(map[string]any)["text"] != "answer" {
			t.Fatalf("empty text block kept: %v", blocks)
		}
	})

	t.Run("other endpoints still get the text version", func(t *testing.T) {
		for _, tc := range []struct {
			name, variant string
			rig           bool
		}{
			{"same listener non-Claude provider", "", true},
			{"non-rig Claude variant", "claude-subscription", false},
		} {
			payload, _ := build(tc.variant, tc.rig)
			result := payload["messages"].([]any)[1].(map[string]any)["content"].([]any)[0].(map[string]any)
			inner := result["content"].([]any)[0].(map[string]any)
			text, _ := inner["text"].(string)
			if inner["type"] != "text" || !strings.HasPrefix(text, "[tool_reference omitted:") {
				t.Fatalf("%s: tool_reference not converted: %v", tc.name, inner)
			}
		}
	})

	t.Run("non-Claude fallback leg gets the text version per attempt", func(t *testing.T) {
		_, wire := build("claude-subscription", true)
		s := &proxyServer{cfg: compileFixture(t, func() fileConfig {
			f := testConfig("http://127.0.0.1:1", "anthropic")
			f.Normalize.UnsupportedContentTypes = map[string]string{"tool_reference": "text"}
			return f
		}())}
		payload := map[string]any{}
		b, _ := json.Marshal(wire)
		json.Unmarshal(b, &payload)
		outBody, outPayload := s.unsupportedNormalizeAttempt(b, payload)
		result := outPayload["messages"].([]any)[1].(map[string]any)["content"].([]any)[0].(map[string]any)
		inner := result["content"].([]any)[0].(map[string]any)
		text, _ := inner["text"].(string)
		if inner["type"] != "text" || !strings.HasPrefix(text, "[tool_reference omitted:") {
			t.Fatalf("fallback body kept native block: %v", inner)
		}
		// The shared payload must stay pristine for a later Claude attempt.
		shared := payload["messages"].([]any)[1].(map[string]any)["content"].([]any)[0].(map[string]any)
		if shared["content"].([]any)[0].(map[string]any)["type"] != "tool_reference" {
			t.Fatal("per-candidate normalization leaked into the shared payload")
		}
		_ = outBody
	})
}

func TestRigThinkingDisplayUpdates(t *testing.T) {
	cases := []struct {
		name     string
		display  any
		want     string
		wantBeta bool
	}{
		{"updates kept", "updates", "updates", true},
		{"summarized becomes omitted", "summarized", "omitted", false},
		{"omitted stays", "omitted", "omitted", false},
		{"missing becomes omitted", nil, "omitted", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			thinking := map[string]any{"type": "enabled", "budget_tokens": 1024}
			if tc.display != nil {
				thinking["display"] = tc.display
			}
			payload := map[string]any{
				"model":    "test",
				"system":   "sys",
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
				"thinking": thinking,
			}
			headers := http.Header{}
			if _, err := adaptRigClaudeRequest(payload, headers); err != nil {
				t.Fatal(err)
			}
			got := payload["thinking"].(map[string]any)["display"]
			if got != tc.want {
				t.Fatalf("display=%v want %v", got, tc.want)
			}
			beta := headers.Get("anthropic-beta")
			hasBeta := strings.Contains(beta, "thinking-display-updates-2026-08-18")
			if hasBeta != tc.wantBeta {
				t.Fatalf("beta header present=%v want %v (beta=%q)", hasBeta, tc.wantBeta, beta)
			}
		})
	}
}
