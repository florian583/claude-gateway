package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// maxClientRetryAfter bounds the Retry-After sent when no route accepts a
// request. Clients retry a bounded number of times; a weekly reset hours away
// must not park them silently, and the message carries the real recovery time.
const maxClientRetryAfter = time.Minute

// routeSkips records, for one request, why each route did not serve it. The
// summary explains a final 429, and consecutive Claude account skips with the
// same cause become one metrics row instead of one row per account.
type routeSkips struct {
	reasons     map[string]int
	order       []string
	retryAt     time.Time
	claudeReset time.Time
	pending     *metricsSample
}

func (k *routeSkips) note(reason string) {
	if k == nil || reason == "" {
		return
	}
	if k.reasons == nil {
		k.reasons = map[string]int{}
	}
	if k.reasons[reason] == 0 {
		k.order = append(k.order, reason)
	}
	k.reasons[reason]++
}

func (k *routeSkips) noteRetry(at time.Time) {
	if k == nil || !at.After(time.Now()) {
		return
	}
	if k.retryAt.IsZero() || at.Before(k.retryAt) {
		k.retryAt = at
	}
}

func (k *routeSkips) noteClaudeReset(at time.Time) {
	if k == nil || !at.After(time.Now()) {
		return
	}
	if k.claudeReset.IsZero() || at.Before(k.claudeReset) {
		k.claudeReset = at
	}
	k.noteRetry(at)
}

// collect returns the samples to persist now. A Claude account skip is held
// while the next skips repeat its provider, model and reason.
func (k *routeSkips) collect(sample metricsSample) []metricsSample {
	if k == nil {
		return []metricsSample{sample}
	}
	if sample.RecordKind == "skip" && sample.ClaudeProfile != "" {
		if p := k.pending; p != nil && p.Provider == sample.Provider && p.Upstream == sample.Upstream && p.FailureReason == sample.FailureReason {
			p.SkipCount++
			p.ClaudeProfile = ""
			return nil
		}
		out := k.flushList()
		held := sample
		held.SkipCount = 1
		k.pending = &held
		return out
	}
	return append(k.flushList(), sample)
}

func (k *routeSkips) flushList() []metricsSample {
	if p := k.flush(); p != nil {
		return []metricsSample{*p}
	}
	return nil
}

func (k *routeSkips) flush() *metricsSample {
	if k == nil || k.pending == nil {
		return nil
	}
	p := k.pending
	k.pending = nil
	if p.SkipCount <= 1 {
		p.SkipCount = 0
	}
	return p
}

// rateLimitError replaces the last route's error with the whole picture: how
// many routes were skipped for each reason, and when the first may recover.
func (k *routeSkips) rateLimitError(model string, last *upstreamRateLimitError) *upstreamRateLimitError {
	if k == nil || len(k.order) == 0 {
		return last
	}
	parts := make([]string, 0, len(k.order))
	for _, reason := range k.order {
		part := fmt.Sprintf("%dx %s", k.reasons[reason], reason)
		if reason == "claude_configured_quota_limit" {
			detail := "gateway quota precheck, no upstream request sent"
			if !k.claudeReset.IsZero() {
				detail += ", earliest reset in " + shortDuration(time.Until(k.claudeReset))
			}
			part += " (" + detail + ")"
		}
		parts = append(parts, part)
	}
	recovery := "unknown"
	retryAt := last.retryAt
	if !k.retryAt.IsZero() {
		recovery = "in " + shortDuration(time.Until(k.retryAt))
		retryAt = k.retryAt
	}
	if limit := time.Now().Add(maxClientRetryAfter); retryAt.After(limit) {
		retryAt = limit
	}
	reason := last.reason
	headers := last.headers
	if k.reasons["concurrency_cap"] > 0 {
		reason = "concurrency_cap"
		headers = nil
	}
	return &upstreamRateLimitError{
		retryAt: retryAt,
		reason:  reason,
		message: fmt.Sprintf("no route accepted model %q: %s; earliest route recovery %s", model, strings.Join(parts, ", "), recovery),
		headers: headers,
	}
}

func shortDuration(d time.Duration) string {
	if d > time.Hour {
		d = d.Round(time.Minute)
	} else {
		d = d.Round(time.Second)
	}
	text := d.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	return text
}

// claudeQuotaResetAt is when the account behind r leaves every window that
// blocks candidate; zero when unknown.
func (s *proxyServer) claudeQuotaResetAt(ctx context.Context, r *http.Request, candidate modelConfig) time.Time {
	if s.cfg.Definition == nil {
		return time.Time{}
	}
	snapshot, err := s.claudeUsageSnapshot(ctx, r)
	if err != nil {
		return time.Time{}
	}
	five, week := s.candidateQuotaThresholds(snapshot, candidate)
	var at time.Time
	for _, window := range []struct {
		usage     claudeUsageWindow
		threshold float64
	}{{snapshot.FiveHour, five}, {snapshot.SevenDay, week}} {
		if window.usage.Utilization >= window.threshold && window.usage.ResetsAt.After(at) {
			at = window.usage.ResetsAt
		}
	}
	return at
}

func (m metricsSample) recordCount() int64 {
	if m.SkipCount > 1 {
		return int64(m.SkipCount)
	}
	return 1
}
