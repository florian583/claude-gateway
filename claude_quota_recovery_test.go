package main

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func setProviderStateForTest(s *proxyServer, key string, state providerRuntimeState) {
	s.providerStateMu.Lock()
	defer s.providerStateMu.Unlock()
	if s.providerStates == nil {
		s.providerStates = map[string]providerRuntimeState{}
	}
	s.providerStates[key] = state
}

func quotaBlockForTest(now time.Time, info map[string]string) providerRuntimeState {
	return providerRuntimeState{
		Reason:        "quota_or_rate_limit",
		BlockedUntil:  now.Add(time.Hour),
		LastFailure:   now.Add(-time.Minute),
		LastUpdated:   now.Add(-time.Minute),
		RateLimitInfo: info,
	}
}

func usageSnapshotForTest(source string, five, seven float64, fiveReset, sevenReset time.Time) claudeUsageSnapshot {
	return claudeUsageSnapshot{
		Source:   source,
		FiveHour: claudeUsageWindow{Utilization: five, ResetsAt: fiveReset},
		SevenDay: claudeUsageWindow{Utilization: seven, ResetsAt: sevenReset},
	}
}

func TestClaudeQuotaResetRecoveryClearsRejectedWindow(t *testing.T) {
	blockedReset := time.Now().Add(4 * time.Hour)
	for _, tc := range []struct {
		name string
		info map[string]string
	}{
		{"five hour rejected", map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
			"Anthropic-Ratelimit-Unified-5h-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
		}},
		{"seven day rejected", map[string]string{
			"Anthropic-Ratelimit-Unified-7d-Status": "rejected",
			"Anthropic-Ratelimit-Unified-7d-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
		}},
		{"representative claim", map[string]string{
			"Anthropic-Ratelimit-Unified-Representative-Claim": "five_hour",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, profile := authRecoveryServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"five_hour":{"utilization":0},"seven_day":{"utilization":0}}`))
			})
			key := "fixture@" + profile.Name
			setProviderStateForTest(s, key, quotaBlockForTest(time.Now(), tc.info))
			setProviderStateForTest(s, "fixture@other", quotaBlockForTest(time.Now(), tc.info))
			setProviderStateForTest(s, key+"#fable", quotaBlockForTest(time.Now(), tc.info))
			if _, err := s.claudeUsageSnapshotRefresh(context.Background(), "Bearer fixture-token", profile, true); err != nil {
				t.Fatal(err)
			}
			if blocked, state := s.providerBlocked(key); blocked {
				t.Fatalf("live usage reset did not clear stale quota block: %+v", state)
			}
			if blocked, _ := s.providerBlocked("fixture@other"); !blocked {
				t.Fatal("recovery cleared another account")
			}
			if blocked, _ := s.providerBlocked(key + "#fable"); !blocked {
				t.Fatal("recovery cleared a model-scoped block")
			}
		})
	}
}

func TestClaudeQuotaResetRecoveryClearsWhenWindowMoves(t *testing.T) {
	s, profile := authRecoveryServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"five_hour":{"utilization":10,"resets_at":"2026-12-11T00:00:00Z"},"seven_day":{"utilization":60,"resets_at":"2026-12-18T00:00:00Z"}}`))
	})
	blockedReset := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	info := map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Status": "rejected",
		"Anthropic-Ratelimit-Unified-7d-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
	}
	key := "fixture@" + profile.Name
	started := time.Now()
	setProviderStateForTest(s, key, quotaBlockForTest(started, info))
	// 7d at 60% is above the sharp-drop proof but its reset window moved past
	// the blocked window's recorded reset, so the block is stale.
	snapshot := usageSnapshotForTest("oauth-api", 10, 60, time.Time{}, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	if !s.recoverClaudeUsageQuotaReset(profile, snapshot, started) {
		t.Fatal("moved reset window did not clear stale quota block")
	}
	if blocked, _ := s.providerBlocked(key); blocked {
		t.Fatal("cleared block still reports blocked")
	}
}

func TestClaudeQuotaResetRecoveryPreservesBlockedWindows(t *testing.T) {
	blockedReset := time.Now().Add(4 * time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name     string
		info     map[string]string
		snapshot claudeUsageSnapshot
	}{
		{"seven day still exhausted", map[string]string{
			"Anthropic-Ratelimit-Unified-7d-Status": "rejected",
			"Anthropic-Ratelimit-Unified-7d-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
		}, usageSnapshotForTest("oauth-api", 10, 100, time.Time{}, time.Time{})},
		{"five hour still high same reset", map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
			"Anthropic-Ratelimit-Unified-5h-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
		}, usageSnapshotForTest("oauth-api", 95, 10, blockedReset, time.Time{})},
		{"five hour sub-second jitter same window", map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
			"Anthropic-Ratelimit-Unified-5h-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
		}, usageSnapshotForTest("oauth-api", 95, 10, blockedReset.Add(500*time.Millisecond), time.Time{})},
		{"five hour two-second jitter same window", map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
			"Anthropic-Ratelimit-Unified-5h-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
		}, usageSnapshotForTest("oauth-api", 95, 10, blockedReset.Add(2*time.Second), time.Time{})},
		{"no window rejection evidence", map[string]string{
			"Anthropic-Ratelimit-Unified-Status": "rejected",
		}, usageSnapshotForTest("oauth-api", 0, 0, time.Time{}, time.Time{})},
		{"non oauth source", map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
			"Anthropic-Ratelimit-Unified-5h-Reset":  strconv.FormatInt(blockedReset.Unix(), 10),
		}, usageSnapshotForTest("oauth-api-stale", 0, 0, time.Time{}, time.Time{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, profile := authRecoveryServer(t, func(w http.ResponseWriter, _ *http.Request) {
				t.Error("unexpected provider request")
			})
			key := "fixture@" + profile.Name
			started := time.Now()
			setProviderStateForTest(s, key, quotaBlockForTest(started, tc.info))
			if s.recoverClaudeUsageQuotaReset(profile, tc.snapshot, started) {
				t.Fatal("recovery cleared a block that still applies")
			}
			if blocked, state := s.providerBlocked(key); !blocked || state.Reason != "quota_or_rate_limit" {
				t.Fatalf("block lost or changed: %+v", state)
			}
		})
	}
}

func TestClaudeQuotaResetRecoveryPreservesNewerFailure(t *testing.T) {
	s, profile := authRecoveryServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"five_hour":{"utilization":0},"seven_day":{"utilization":0}}`))
	})
	key := "fixture@" + profile.Name
	state := quotaBlockForTest(time.Now(), map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
	})
	state.LastFailure = time.Now().Add(time.Minute)
	setProviderStateForTest(s, key, state)
	started := time.Now().Add(-time.Hour)
	if s.recoverClaudeUsageQuotaReset(profile, usageSnapshotForTest("oauth-api", 0, 0, time.Time{}, time.Time{}), started) {
		t.Fatal("older fetch cleared a newer in-flight failure")
	}
	if blocked, _ := s.providerBlocked(key); !blocked {
		t.Fatal("newer failure's block was cleared")
	}
}

func TestClaudeQuotaResetRecoveryPreservesOtherReasons(t *testing.T) {
	for _, reason := range []string{"auth_exhausted", "auth_unavailable", "account_on_hold"} {
		t.Run(reason, func(t *testing.T) {
			s, profile := authRecoveryServer(t, func(w http.ResponseWriter, _ *http.Request) {
				t.Error("unexpected provider request")
			})
			key := "fixture@" + profile.Name
			started := time.Now()
			state := quotaBlockForTest(started, map[string]string{
				"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
			})
			state.Reason = reason
			setProviderStateForTest(s, key, state)
			if s.recoverClaudeUsageQuotaReset(profile, usageSnapshotForTest("oauth-api", 0, 0, time.Time{}, time.Time{}), started) {
				t.Fatal("quota recovery cleared a non-quota block")
			}
			if blocked, got := s.providerBlocked(key); !blocked || got.Reason != reason {
				t.Fatalf("non-quota block changed: %+v", got)
			}
		})
	}
}

func TestClaudeQuotaResetRecoveryRejectsCachedOrFailedProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		cached bool
	}{
		{"cache hit", 200, true},
		{"unauthorized stale fallback", 401, false},
		{"rate limited stale fallback", 429, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s, profile := authRecoveryServer(t, func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.WriteHeader(tc.status)
				w.Write([]byte(`{"five_hour":{"utilization":0},"seven_day":{"utilization":0}}`))
			})
			key := "fixture@" + profile.Name
			setProviderStateForTest(s, key, quotaBlockForTest(time.Now(), map[string]string{
				"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
				"Anthropic-Ratelimit-Unified-5h-Reset":  strconv.FormatInt(time.Now().Add(4*time.Hour).Unix(), 10),
			}))
			s.claudeUse.snapshots = map[string]claudeUsageSnapshot{
				claudeTokenKey("Bearer fixture-token"): {Profile: profile.Name, Source: "oauth-api", FetchedAt: time.Now()},
			}
			s.claudeUsageSnapshotRefresh(context.Background(), "Bearer fixture-token", profile, !tc.cached)
			if blocked, state := s.providerBlocked(key); !blocked || state.Reason != "quota_or_rate_limit" {
				t.Fatalf("cached or failed fetch cleared quota block: %+v", state)
			}
			if tc.cached && calls != 0 {
				t.Fatal("cache hit made an unnecessary verification request")
			}
		})
	}
}
