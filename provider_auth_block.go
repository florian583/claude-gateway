package main

import (
	"log"
	"net/http"
	"sync"
	"time"
)

const (
	providerCredentialRejectedReason = "auth_rejected"
	// A rejected credential the proxy cannot compare later (OAuth, environment)
	// rests for a fixed time instead.
	providerCredentialRejectedCooldown = 15 * time.Minute
	rejectedKeyBlock                   = 24 * time.Hour
	rejectedKeyRecheck                 = time.Minute
	maxCredentialRetryDelay            = time.Hour
)

type rejectedProviderKey struct {
	fingerprint string
	checkedAt   time.Time
}

var rejectedProviderKeys sync.Map // provider name -> rejectedProviderKey

// credentialRetryDelay doubles from one minute per consecutive failure. A
// profile that needs a new login fails until a person signs in again; retrying
// it every minute only spawns a refresh helper and a log line each time.
func credentialRetryDelay(failures int) time.Duration {
	delay := time.Minute
	for i := 1; i < failures && delay < maxCredentialRetryDelay; i++ {
		delay *= 2
	}
	return min(delay, maxCredentialRetryDelay)
}

// blockRejectedCredentials keeps a provider whose key was rejected out of the
// fallback chains until that key changes. An expired or revoked API key does
// not recover by itself, so retrying it adds a failed round trip to every
// request. A 401 rejects the key for the whole provider; a 403 may deny one
// model only. Claude subscription accounts keep their own login handling.
func (s *proxyServer) blockRejectedCredentials(providerName, runtimeProviderName string, candidate modelConfig, status int) {
	duration := providerCredentialRejectedCooldown
	if raw, ok := authTokenCache.Load(providerName); ok {
		if cached, ok := raw.(cachedAuthToken); ok && cached.token != "" {
			rejectedProviderKeys.Store(providerName, rejectedProviderKey{fingerprint: credentialFingerprint([]byte(cached.token)), checkedAt: time.Now()})
			duration = rejectedKeyBlock
		}
	}
	authTokenCache.Delete(providerName)
	key := runtimeProviderName
	if status == http.StatusForbidden {
		key = routeHealthKey(runtimeProviderName, candidate)
	}
	if s.markProviderBlocked(key, providerCredentialRejectedReason, duration) {
		until := "its key changes"
		if duration == providerCredentialRejectedCooldown {
			until = duration.String() + " passes"
		}
		log.Printf("provider credentials rejected provider=%s upstream=%q status=%d; skipping until %s", providerName, candidate.Upstream, status, until)
	}
}

// rejectedKeyReplaced re-reads a rejected key at most once a minute while
// requests want its provider, and lifts the block once the key has changed.
func (s *proxyServer) rejectedKeyReplaced(providerName, runtimeProviderName string, candidate modelConfig) bool {
	raw, ok := rejectedProviderKeys.Load(providerName)
	if !ok {
		return false
	}
	record := raw.(rejectedProviderKey)
	if time.Since(record.checkedAt) < rejectedKeyRecheck {
		return false
	}
	record.checkedAt = time.Now()
	rejectedProviderKeys.Store(providerName, record)
	token, _, err := resolveProviderAuthToken(s.cfg.Providers[providerName])
	if err != nil || token == "" || credentialFingerprint([]byte(token)) == record.fingerprint {
		return false
	}
	rejectedProviderKeys.Delete(providerName)
	authTokenCache.Store(providerName, cachedAuthToken{token: token, fetched: time.Now()})
	for _, key := range []string{runtimeProviderName, routeHealthKey(runtimeProviderName, candidate)} {
		if blocked, state := s.providerBlocked(key); blocked && state.Reason == providerCredentialRejectedReason {
			s.clearProviderBlock(key)
		}
	}
	log.Printf("provider key replaced provider=%s; route re-enabled", providerName)
	return true
}
