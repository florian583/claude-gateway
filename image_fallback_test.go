package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func imageHistoryPayload() map[string]any {
	return map[string]any{"model": "test", "max_tokens": 16, "messages": []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
			map[string]any{"type": "text", "text": "old screenshot"},
		}},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "t1", "name": "Read", "input": map[string]any{"type": "image"}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
		}}}},
	}}
}

func TestImageHistoryKeepsTextOnlyFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		quotaBlocked bool
		want         string
	}{
		{"claude_reads_images", false, "first"},
		{"text_only_fallback", true, "glm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat-test-")
				if id == "" {
					id = "glm"
				}
				body, _ := io.ReadAll(r.Body)
				var payload map[string]any
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Error(err)
				}
				if hasImage := hasImageBlocks(payload); hasImage != (id != "glm") {
					t.Errorf("provider=%s image present=%v", id, hasImage)
				}
				if id == "glm" && strings.Count(string(body), omittedImageText) != 2 {
					t.Errorf("text-only route lacks omitted-image notes: %s", body)
				}
				if id == "glm" && !strings.Contains(string(body), `"input":{"type":"image"}`) {
					t.Errorf("tool input changed: %s", body)
				}
				mu.Lock()
				calls = append(calls, id)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, testMessageResponse)
			}))
			defer upstream.Close()
			f := testClaudeConfig(t)
			m := f.Models["model"]
			f.Providers["glm"] = providerDefinition{Protocol: "anthropic", BaseURL: upstream.URL, Billing: "local", Auth: authDefinition{Type: "none"}}
			m.Provider, m.Upstream, m.SupportsImages = "glm", "zai/glm-5.3-flash", false
			f.Models["glm"] = m
			f.Chains["main"] = chainDefinition{Steps: []chainStep{{Model: "glm"}, {Model: "model"}}}
			cfg := compileFixture(t, f)
			p := cfg.Providers["endpoint"]
			p.BaseURL = upstream.URL
			cfg.Providers["endpoint"] = p
			seedTestCredentials(t, cfg)
			s := testProxy(t, cfg)
			if tc.quotaBlocked {
				for _, profile := range cfg.ClaudeUsage.AccountProfiles {
					s.markProviderBlocked("endpoint@"+profile.Name, "quota_exhausted", time.Hour)
				}
			}
			body, _ := json.Marshal(imageHistoryPayload())
			out := sendTestRequest(s, string(body))
			mu.Lock()
			got := strings.Join(calls, ",")
			mu.Unlock()
			if out.Code != http.StatusOK || got != tc.want {
				t.Fatalf("status=%d calls=%q want=%q body=%s", out.Code, got, tc.want, out.Body.String())
			}
		})
	}
}

func TestReplaceImageBlocksKeepsOriginal(t *testing.T) {
	original := imageHistoryPayload()
	body, _ := json.Marshal(original)
	gotBody, got := replaceImageBlocks(body, original)
	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatal(err)
	}
	if hasImageBlocks(got) || hasImageBlocks(decoded) {
		t.Fatalf("image retained: %s", gotBody)
	}
	if !hasImageBlocks(original) {
		t.Fatal("original mutated")
	}
}

// hasImageBlocks ignores the tool_use input, which carries arbitrary JSON.
func hasImageBlocks(payload map[string]any) bool {
	messages := payload["messages"].([]any)
	return requestContentTypes(map[string]any{"messages": messages[:1]})["image"] || requestContentTypes(map[string]any{"messages": messages[2:]})["image"]
}
