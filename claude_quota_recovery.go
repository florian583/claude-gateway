package main

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// rateLimitInfoValue reads a rate-limit header recorded on a provider state.
// Header keys arrive in their original casing, so the lookup is case-insensitive.
func rateLimitInfoValue(info map[string]string, name string) string {
	for key, value := range info {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

// claudeWindowResetRecovered reports whether a usage window proves its quota
// block expired: utilization fell far below exhaustion, the window cleared
// entirely, or the recorded reset moved past the blocked window's reset.
func claudeWindowResetRecovered(window claudeUsageWindow, resetHeader string, threshold float64) bool {
	if window.Utilization >= threshold {
		return false
	}
	if window.Utilization <= 50 {
		return true
	}
	if window.ResetsAt.IsZero() {
		return true
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(resetHeader), 10, 64)
	if err != nil {
		return false
	}
	return window.ResetsAt.After(time.Unix(sec, 0).Add(time.Minute))
}

// claudeQuotaRecoveryThresholds resolves the strictest applicable utilization
// threshold for a Claude account profile: the usage policy baseline tightened
// by any lower per-profile definition.
func (s *proxyServer) claudeQuotaRecoveryThresholds(profile string) (five, seven float64) {
	five = s.cfg.ClaudeUsage.FiveHourThresholdPct
	if five <= 0 {
		five = 100
	}
	seven = s.cfg.ClaudeUsage.sevenDayThresholdForProfile(profile)
	if seven <= 0 {
		seven = 100
	}
	if s.cfg.Definition != nil {
		if p, ok := s.cfg.Definition.Profiles[profile]; ok {
			if p.FiveHourThresholdPct > 0 && p.FiveHourThresholdPct < five {
				five = p.FiveHourThresholdPct
			}
			if p.SevenDayThresholdPct > 0 && p.SevenDayThresholdPct < seven {
				seven = p.SevenDayThresholdPct
			}
		}
		for _, pool := range s.cfg.Definition.AccountPools {
			member := false
			for _, name := range pool.Profiles {
				if name == profile {
					member = true
					break
				}
			}
			if !member {
				continue
			}
			if pool.FiveHourThresholdPct > 0 && pool.FiveHourThresholdPct < five {
				five = pool.FiveHourThresholdPct
			}
			if pool.SevenDayThresholdPct > 0 && pool.SevenDayThresholdPct < seven {
				seven = pool.SevenDayThresholdPct
			}
		}
	}
	return five, seven
}

// recoverClaudeUsageQuotaReset clears a stale quota_or_rate_limit block after a
// live OAuth usage fetch proves the rejected window(s) actually reset. Without
// recorded 5h/7d rejection evidence the block is preserved, so non-window 429s
// keep their cooldown instead of retry-storming.
func (s *proxyServer) recoverClaudeUsageQuotaReset(profile claudeUsageProfile, snapshot claudeUsageSnapshot, started time.Time) bool {
	if profile.Name == "" || s.cfg.ClaudeUsage.Provider == "" || started.IsZero() || snapshot.Source != "oauth-api" {
		return false
	}
	s.providerStateMu.Lock()
	defer s.providerStateMu.Unlock()
	key := s.cfg.ClaudeUsage.Provider + "@" + profile.Name
	state := s.providerStates[key]
	now := s.accountNow()
	if state.Reason != "quota_or_rate_limit" || !state.BlockedUntil.After(now) || state.LastFailure.After(started) {
		return false
	}
	fiveRejected := strings.EqualFold(rateLimitInfoValue(state.RateLimitInfo, "Anthropic-Ratelimit-Unified-5h-Status"), "rejected")
	sevenRejected := strings.EqualFold(rateLimitInfoValue(state.RateLimitInfo, "Anthropic-Ratelimit-Unified-7d-Status"), "rejected")
	if !fiveRejected && !sevenRejected {
		claim := strings.ToLower(strings.TrimSpace(rateLimitInfoValue(state.RateLimitInfo, "Anthropic-Ratelimit-Unified-Representative-Claim")))
		fiveRejected = claim == "five_hour"
		sevenRejected = claim == "seven_day"
	}
	if !fiveRejected && !sevenRejected {
		return false
	}
	fiveThreshold, sevenThreshold := s.claudeQuotaRecoveryThresholds(profile.Name)
	if snapshot.FiveHour.Utilization >= fiveThreshold || snapshot.SevenDay.Utilization >= sevenThreshold {
		return false
	}
	if fiveRejected && !claudeWindowResetRecovered(snapshot.FiveHour, rateLimitInfoValue(state.RateLimitInfo, "Anthropic-Ratelimit-Unified-5h-Reset"), fiveThreshold) {
		return false
	}
	if sevenRejected && !claudeWindowResetRecovered(snapshot.SevenDay, rateLimitInfoValue(state.RateLimitInfo, "Anthropic-Ratelimit-Unified-7d-Reset"), sevenThreshold) {
		return false
	}
	state.BlockedUntil = time.Time{}
	state.Reason = ""
	state.LastUpdated = now
	s.providerStates[key] = state
	s.recordEvent("provider_unblocked", key, "quota_reset_verified", fmt.Sprintf("5h=%.1f%% 7d=%.1f%%", snapshot.FiveHour.Utilization, snapshot.SevenDay.Utilization))
	log.Printf("Claude account profile=%q cleared stale quota cooldown after live OAuth usage reset fiveHour=%.1f%% sevenDay=%.1f%%", profile.Name, snapshot.FiveHour.Utilization, snapshot.SevenDay.Utilization)
	return true
}
