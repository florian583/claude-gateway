package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
)

// Anthropic encrypts each advisor reply for the organization of the Claude
// account that produced it, and rejects a whole request whose history holds a
// reply it cannot decrypt ("Advisor tool result content could not be
// processed"). Account failover inside one conversation therefore replaces the
// replies encrypted for another organization, and the advisor calls they
// answer, with text notes; replies for the sending account stay native.

type adaptedRequest struct {
	body    []byte
	payload map[string]any
}

const (
	advisorCallText    = "[Advisor consulted.]"
	advisorOmittedText = "[Advisor reply omitted: it is encrypted for another Claude account.]"
)

var embeddedUUIDPattern = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// advisorResultOrganization reads the organization identifier that opens a
// redacted advisor reply's encrypted payload.
func advisorResultOrganization(block map[string]any) (string, bool) {
	content, _ := block["content"].(map[string]any)
	if content == nil || content["type"] != "advisor_redacted_result" {
		return "", false
	}
	encrypted, _ := content["encrypted_content"].(string)
	prefix := encrypted[:min(len(encrypted), 160)]
	raw, err := base64.StdEncoding.DecodeString(prefix[:len(prefix)/4*4])
	if err != nil {
		return "", false
	}
	match := embeddedUUIDPattern.Find(raw)
	return string(match), match != nil
}

// replaceForeignAdvisorResults returns the request for an account of org. With
// org empty, every redacted reply is replaced: the account's organization is
// unknown, or Anthropic already refused one of them in this request.
func replaceForeignAdvisorResults(body []byte, payload map[string]any, org string) ([]byte, map[string]any, int) {
	messages, _ := payload["messages"].([]any)
	foreign := map[string]bool{}
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		content, _ := message["content"].([]any)
		for _, item := range content {
			block, _ := item.(map[string]any)
			if block["type"] != "advisor_tool_result" {
				continue
			}
			id, _ := block["tool_use_id"].(string)
			owner, known := advisorResultOrganization(block)
			if id != "" && (org == "" && known || known && owner != org) {
				foreign[id] = true
			}
		}
	}
	if len(foreign) == 0 {
		return body, payload, 0
	}
	adapted := make([]any, len(messages))
	for i, raw := range messages {
		adapted[i] = raw
		message, _ := raw.(map[string]any)
		content, _ := message["content"].([]any)
		var replaced []any
		for j, item := range content {
			block, _ := item.(map[string]any)
			text := ""
			switch block["type"] {
			case "advisor_tool_result":
				if id, _ := block["tool_use_id"].(string); foreign[id] {
					text = advisorOmittedText
				}
			case "server_tool_use":
				if id, _ := block["id"].(string); foreign[id] {
					text = advisorCallText
				}
			}
			if text == "" {
				continue
			}
			if replaced == nil {
				replaced = append([]any(nil), content...)
			}
			note := map[string]any{"type": "text", "text": text}
			if cache, ok := block["cache_control"]; ok {
				note["cache_control"] = cache
			}
			replaced[j] = note
		}
		if replaced != nil {
			copyMessage := make(map[string]any, len(message))
			for key, value := range message {
				copyMessage[key] = value
			}
			copyMessage["content"] = replaced
			adapted[i] = copyMessage
		}
	}
	copyPayload := make(map[string]any, len(payload))
	for key, value := range payload {
		copyPayload[key] = value
	}
	copyPayload["messages"] = adapted
	encoded, err := json.Marshal(copyPayload)
	if err != nil {
		return body, payload, 0
	}
	return encoded, copyPayload, len(foreign)
}

type advisorOrganizationsContextKey struct{}

// advisorOrganizationCounts counts the conversation's redacted advisor replies
// per organization that can read them.
func advisorOrganizationCounts(payload map[string]any) map[string]int {
	counts := map[string]int{}
	messages, _ := payload["messages"].([]any)
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		content, _ := message["content"].([]any)
		for _, item := range content {
			block, _ := item.(map[string]any)
			if block["type"] != "advisor_tool_result" {
				continue
			}
			if org, ok := advisorResultOrganization(block); ok {
				counts[org]++
			}
		}
	}
	return counts
}

func withAdvisorOrganizations(r *http.Request, counts map[string]int) *http.Request {
	if len(counts) == 0 {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), advisorOrganizationsContextKey{}, counts))
}

func advisorOrganizationsFromRequest(r *http.Request) map[string]int {
	counts, _ := r.Context().Value(advisorOrganizationsContextKey{}).(map[string]int)
	return counts
}

// preferAdvisorAccounts orders each run of Claude account attempts for one
// model so the accounts that can read more of the conversation's advisor
// replies come first. The conversation's selected account keeps its place:
// leaving it would discard its warm prompt cache.
func (s *proxyServer) preferAdvisorAccounts(attempts []claudeCandidateAttempt, counts map[string]int, selected string) []claudeCandidateAttempt {
	if len(counts) == 0 {
		return attempts
	}
	readable := map[string]int{}
	for _, attempt := range attempts {
		if name := attempt.profile.Name; name != "" {
			if _, done := readable[name]; !done {
				readable[name] = counts[s.claudeProfileOrganization(attempt.profile)]
			}
		}
	}
	ordered := append([]claudeCandidateAttempt(nil), attempts...)
	for start := 0; start < len(ordered); {
		end := start + 1
		if ordered[start].profile.Name == "" {
			start = end
			continue
		}
		for end < len(ordered) && ordered[end].profile.Name != "" && ordered[end].model.Upstream == ordered[start].model.Upstream {
			end++
		}
		from := start
		if ordered[start].profile.Name == selected {
			from++
		}
		run := ordered[from:end]
		sort.SliceStable(run, func(i, j int) bool { return readable[run[i].profile.Name] > readable[run[j].profile.Name] })
		start = end
	}
	return ordered
}

func (s *proxyServer) claudeProfileOrganization(profile claudeUsageProfile) string {
	_, org, _ := strings.Cut(s.claudeProfileAccountKey(profile), "organization:")
	return org
}

func advisorResultRejected(body []byte) bool {
	return strings.Contains(strings.ToLower(string(body)), "advisor tool result content could not be processed")
}
