package main

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const morphMinimumUncachedInput = 8192

// observeMorphAllowance rests a Morph route when the uncached-input allowance
// Morph reports on a response is nearly spent. The next request would almost
// surely get a 429 after a full round trip; the rest lasts until the per-minute
// allowance refills to the minimum.
func (s *proxyServer) observeMorphAllowance(providerName, runtimeProviderName string, candidate modelConfig, header http.Header) {
	if s.cfg.Providers[providerName].Variant != "morph-ultra" {
		return
	}
	remaining, ok := headerInt(header, "X-Morph-Ultra-Uncached-Input-Remaining")
	if !ok {
		return
	}
	limit, ok := headerInt(header, "X-Morph-Ultra-Uncached-Input-Limit")
	if !ok || limit <= 0 {
		return
	}
	burst, _ := headerInt(header, "X-Morph-Ultra-Uncached-Input-Burst-Remaining")
	available := remaining + burst
	if available >= morphMinimumUncachedInput {
		return
	}
	refill := time.Duration(float64(morphMinimumUncachedInput-available) / float64(limit) * float64(time.Minute))
	s.markProviderBlocked(routeHealthKey(runtimeProviderName, candidate), temporaryRateLimitReason, min(max(refill, 5*time.Second), time.Minute))
}

func headerInt(header http.Header, name string) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(header.Get(name)), 10, 64)
	return value, err == nil
}
