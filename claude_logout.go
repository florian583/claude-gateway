package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// A Claude account is logged out when its stored credential cannot yield a
// token without a person signing in again: no refresh token and no usable
// access token, or a refresh token that keeps failing. Refresh helpers, usage
// polls and inference attempts all skip it; only a cheap Keychain read every
// claudeLogoutRecheck looks for a changed credential, which a new login writes.
var errClaudeLoggedOut = errors.New("Claude account is logged out; sign in again to re-enable it")

const (
	claudeLogoutRecheck     = 5 * time.Minute
	keychainItemNotFoundRC  = 44
	claudeLoggedOutReason   = "auth_logged_out"
	claudeLoggedOutSkipKind = "claude_logged_out"
)

type claudeLogoutRecord struct {
	fingerprint string
	checkedAt   time.Time
}

var (
	claudeLoggedOutCredentials sync.Map // credentials service -> claudeLogoutRecord
	claudeLastCredentialRead   sync.Map // credentials service -> fingerprint of the last Keychain read
)

func credentialFingerprint(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func claudeCredentialLoggedOut(service string) bool {
	_, ok := claudeLoggedOutCredentials.Load(service)
	return ok
}

func markClaudeCredentialLoggedOut(profile claudeUsageProfile, fingerprint string) {
	if _, loaded := claudeLoggedOutCredentials.Swap(profile.CredentialsService, claudeLogoutRecord{fingerprint: fingerprint, checkedAt: time.Now()}); !loaded {
		log.Printf("Claude account logged out profile=%q: no refresh, usage poll or request until its stored credential changes", profile.Name)
	}
}

// isClaudeAccountOnHoldText reports whether an upstream error payload says the
// Claude account itself is suspended rather than merely unauthenticated.
func isClaudeAccountOnHoldText(text string) bool {
	lowered := strings.ToLower(text)
	return strings.Contains(lowered, "account_on_hold") || strings.Contains(lowered, "claude.ai/restricted")
}

// claudeAccountOnHoldError marks a usage-poll response that carried the
// account-hold marker, so the caller can quarantine the profile at once.
type claudeAccountOnHoldError struct{ status int }

func (e *claudeAccountOnHoldError) Error() string {
	return fmt.Sprintf("Claude account is on hold (usage endpoint status %d)", e.status)
}

// markClaudeAccountOnHold blocks a suspended account on the first response
// carrying the hold marker, instead of waiting out the refresh-failure
// quarantine. A later sign-in writes a different Keychain credential, whose
// fingerprint no longer matches and clears the record on the next recheck.
func markClaudeAccountOnHold(profile claudeUsageProfile, fingerprint string) {
	if fingerprint == "" {
		if raw, ok := claudeLastCredentialRead.Load(profile.CredentialsService); ok {
			fingerprint = raw.(string)
		}
	}
	if fingerprint == "" {
		fingerprint = "on_hold"
	}
	markClaudeCredentialLoggedOut(profile, fingerprint)
}

func clearClaudeCredentialLogout(profile claudeUsageProfile, why string) {
	if _, loaded := claudeLoggedOutCredentials.LoadAndDelete(profile.CredentialsService); loaded {
		log.Printf("Claude account re-enabled profile=%q: %s", profile.Name, why)
	}
}

// readClaudeKeychainCredential returns the stored credential, or no bytes and
// no error when the Keychain holds no item for the service.
func readClaudeKeychainCredential(ctx context.Context, service string) ([]byte, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(commandCtx, "security", "find-generic-password", "-s", service, "-w").Output()
	if commandCtx.Err() != nil {
		return nil, commandCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == keychainItemNotFoundRC {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Claude OAuth credential: %w", err)
	}
	return output, nil
}

// claudeLogoutCheck reports whether a logged-out record still stands for the
// credential just read, and clears the record when a new login changed it.
func claudeLogoutCheck(profile claudeUsageProfile, fingerprint string) bool {
	raw, ok := claudeLoggedOutCredentials.Load(profile.CredentialsService)
	if !ok {
		return false
	}
	if raw.(claudeLogoutRecord).fingerprint == fingerprint {
		claudeLoggedOutCredentials.Store(profile.CredentialsService, claudeLogoutRecord{fingerprint: fingerprint, checkedAt: time.Now()})
		return true
	}
	clearClaudeCredentialLogout(profile, "stored credential changed")
	return false
}

func claudeLogoutRecheckDue(service string) bool {
	raw, ok := claudeLoggedOutCredentials.Load(service)
	return ok && time.Since(raw.(claudeLogoutRecord).checkedAt) >= claudeLogoutRecheck
}

// countTokensClaudeProfile picks a pool account for a token count: counting
// spends no quota, but an inference-only request carries no selected account.
func (s *proxyServer) countTokensClaudeProfile(r *http.Request, providerName string, selected modelConfig) (claudeUsageProfile, bool) {
	for _, profile := range s.profilesForCandidate(selected, r) {
		if claudeCredentialLoggedOut(profile.CredentialsService) {
			continue
		}
		if blocked, _ := s.providerBlockForCandidate(providerName+"@"+profile.Name, selected); blocked {
			continue
		}
		return profile, true
	}
	return claudeUsageProfile{}, false
}

// quarantineFailedRefresh marks an account logged out after its refresh token
// failed repeatedly, keyed to the credential the refresh helper last read.
func quarantineFailedRefresh(profile claudeUsageProfile) {
	if fingerprint, ok := claudeLastCredentialRead.Load(profile.CredentialsService); ok {
		markClaudeCredentialLoggedOut(profile, fingerprint.(string))
	}
}
