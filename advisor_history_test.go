package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	nativeAdvisorOrg  = "00000000-0000-4000-8000-0000000000aa"
	foreignAdvisorOrg = "00000000-0000-4000-8000-0000000000bb"
)

func syntheticAdvisorResult(id, org string) map[string]any {
	raw := append([]byte("\x12\x10\n*\x08\x16\x18\x02\"$"), []byte(org+"synthetic-advisor-payload")...)
	return map[string]any{"type": "advisor_tool_result", "tool_use_id": id, "content": map[string]any{"type": "advisor_redacted_result", "encrypted_content": base64.StdEncoding.EncodeToString(raw)}}
}

func advisorHistoryPayload() map[string]any {
	call := func(id string) map[string]any {
		return map[string]any{"type": "server_tool_use", "id": id, "name": "advisor", "input": map[string]any{}}
	}
	return map[string]any{"model": "test", "max_tokens": 16, "messages": []any{
		map[string]any{"role": "user", "content": "start"},
		map[string]any{"role": "assistant", "content": []any{call("srv_foreign"), syntheticAdvisorResult("srv_foreign", foreignAdvisorOrg), map[string]any{"type": "text", "text": "noted"}}},
		map[string]any{"role": "user", "content": "next"},
		map[string]any{"role": "assistant", "content": []any{call("srv_native"), syntheticAdvisorResult("srv_native", nativeAdvisorOrg), map[string]any{"type": "text", "text": "ok"}}},
		map[string]any{"role": "user", "content": "go on"},
	}}
}

func advisorOrganizations(payload map[string]any) []string {
	var orgs []string
	for _, raw := range payload["messages"].([]any) {
		content, _ := raw.(map[string]any)["content"].([]any)
		for _, item := range content {
			if org, ok := advisorResultOrganization(item.(map[string]any)); ok {
				orgs = append(orgs, org)
			}
		}
	}
	return orgs
}

func TestReplaceForeignAdvisorResults(t *testing.T) {
	original := advisorHistoryPayload()
	body, _ := json.Marshal(original)
	gotBody, got, replaced := replaceForeignAdvisorResults(body, original, nativeAdvisorOrg)
	if replaced != 1 || strings.Join(advisorOrganizations(got), ",") != nativeAdvisorOrg {
		t.Fatalf("replaced=%d orgs=%v", replaced, advisorOrganizations(got))
	}
	foreign := got["messages"].([]any)[1].(map[string]any)["content"].([]any)
	if foreign[0].(map[string]any)["text"] != advisorCallText || foreign[1].(map[string]any)["text"] != advisorOmittedText {
		t.Fatalf("foreign advisor call not replaced: %v", foreign)
	}
	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil || len(advisorOrganizations(decoded)) != 1 {
		t.Fatalf("encoded body mismatch: %s", gotBody)
	}
	if len(advisorOrganizations(original)) != 2 {
		t.Fatal("original mutated")
	}
	if _, all, replaced := replaceForeignAdvisorResults(body, original, ""); replaced != 2 || len(advisorOrganizations(all)) != 0 {
		t.Fatalf("unknown account kept replies: replaced=%d", replaced)
	}
	if sameBody, _, replaced := replaceForeignAdvisorResults(body, map[string]any{"messages": []any{}}, nativeAdvisorOrg); replaced != 0 || string(sameBody) != string(body) {
		t.Fatal("request without advisor history changed")
	}
}

func writeProfileOrganization(t *testing.T, configDir, org string) {
	t.Helper()
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, ".claude.json"), []byte(`{"oauthAccount":{"organizationUuid":"`+org+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAdvisorReadersPreferredAfterSelectedAccount(t *testing.T) {
	f := testClaudeConfig(t)
	writeProfileOrganization(t, f.Profiles["second"].ConfigDir, foreignAdvisorOrg)
	s := testProxy(t, compileFixture(t, f))
	first, second := s.cfg.ClaudeUsage.AccountProfiles["first"], s.cfg.ClaudeUsage.AccountProfiles["second"]
	model := modelConfig{Provider: "endpoint", Upstream: "claude-test-model"}
	attempts := []claudeCandidateAttempt{{model: model, profile: first}, {model: model, profile: second}, {model: modelConfig{Provider: "glm", Upstream: "glm"}}}
	counts := advisorOrganizationCounts(advisorHistoryPayload())
	if counts[foreignAdvisorOrg] != 1 || counts[nativeAdvisorOrg] != 1 {
		t.Fatalf("counts=%v", counts)
	}
	names := func(list []claudeCandidateAttempt) string {
		var out []string
		for _, a := range list {
			out = append(out, firstNonEmpty(a.profile.Name, a.model.Upstream))
		}
		return strings.Join(out, ",")
	}
	if got := names(s.preferAdvisorAccounts(attempts, counts, "")); got != "second,first,glm" {
		t.Fatalf("fresh order=%s", got)
	}
	if got := names(s.preferAdvisorAccounts(attempts, counts, "first")); got != "first,second,glm" {
		t.Fatalf("selected account moved: %s", got)
	}
	chosen, _, _, _ := s.chooseClaudeAccountWithPolicy([]availableClaudeAccount{{profile: first}, {profile: second, advisorReplies: 1}}, "", claudeUsageProfile{}, false, false, false, modelConfig{})
	if chosen.profile.Name != "second" {
		t.Fatalf("fresh pin ignored advisor replies: %s", chosen.profile.Name)
	}
	pinned, _, _, _ := s.chooseClaudeAccountWithPolicy([]availableClaudeAccount{{profile: first}, {profile: second, advisorReplies: 1}}, "", first, false, false, false, modelConfig{})
	if pinned.profile.Name != "first" {
		t.Fatalf("live pin overridden: %s", pinned.profile.Name)
	}
}

func TestClaudeFailoverAdaptsForeignAdvisorReplies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		knownOrg  bool
		wantCalls string
	}{
		{"known_account_org", true, "first"},
		{"rejection_then_next_account", false, "first,second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-ant-oat-test-")
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				mu.Lock()
				calls = append(calls, id)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				for _, org := range advisorOrganizations(payload) {
					if org != nativeAdvisorOrg {
						w.WriteHeader(http.StatusBadRequest)
						io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"Advisor tool result content could not be processed."}}`)
						return
					}
				}
				io.WriteString(w, testMessageResponse)
			}))
			defer upstream.Close()
			f := testClaudeConfig(t)
			if tc.knownOrg {
				dir := f.Profiles["first"].ConfigDir
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"00000000-0000-4000-8000-0000000000a1","organizationUuid":"`+nativeAdvisorOrg+`"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := compileFixture(t, f)
			p := cfg.Providers["endpoint"]
			p.BaseURL = upstream.URL
			cfg.Providers["endpoint"] = p
			seedTestCredentials(t, cfg)
			s := testProxy(t, cfg)
			body, _ := json.Marshal(advisorHistoryPayload())
			out := sendTestRequest(s, string(body))
			mu.Lock()
			got := strings.Join(calls, ",")
			mu.Unlock()
			if out.Code != http.StatusOK || got != tc.wantCalls {
				t.Fatalf("status=%d calls=%q want=%q body=%s", out.Code, got, tc.wantCalls, out.Body.String())
			}
		})
	}
}
