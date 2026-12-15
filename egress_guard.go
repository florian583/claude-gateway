package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

// egressGuardConfig pins the listed providers to a small set of approved exit
// IPv4s. A background witness probe keeps fresh evidence; when evidence is
// missing, stale, or reports an unapproved exit, every protected upstream
// fails closed before dialing, in-flight streams are killed, and recovery
// requires recoverySuccesses consecutive approved observations.
type egressGuardConfig struct {
	Enabled               bool     `json:"enabled"`
	AllowedIPv4s          []string `json:"allowedIPv4s,omitempty"`
	ProtectedProviders    []string `json:"protectedProviders,omitempty"`
	ProbeURLs             []string `json:"probeURLs,omitempty"`
	ProbeIntervalSeconds  int      `json:"probeIntervalSeconds,omitempty"`
	ProbeTimeoutSeconds   int      `json:"probeTimeoutSeconds,omitempty"`
	MaxEvidenceAgeSeconds int      `json:"maxEvidenceAgeSeconds,omitempty"`
	RecoverySuccesses     int      `json:"recoverySuccesses,omitempty"`
}

func validateEgressGuard(g egressGuardConfig, providers map[string]providerConfig) error {
	if len(g.AllowedIPv4s) == 0 {
		return errors.New("egressGuard.allowedIPv4s must list at least one approved exit IPv4")
	}
	for _, raw := range g.AllowedIPv4s {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is4() {
			return fmt.Errorf("egressGuard.allowedIPv4s entry %q is not a literal IPv4 address", raw)
		}
	}
	for _, name := range g.ProtectedProviders {
		if _, ok := providers[name]; !ok {
			return fmt.Errorf("egressGuard.protectedProviders references unknown provider %q", name)
		}
	}
	for _, raw := range g.ProbeURLs {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("egressGuard.probeURLs entry %q must be an https URL with a host", raw)
		}
	}
	if g.ProbeIntervalSeconds < 1 || g.ProbeIntervalSeconds > 300 ||
		g.ProbeTimeoutSeconds < 1 || g.ProbeTimeoutSeconds > 30 ||
		g.MaxEvidenceAgeSeconds < g.ProbeIntervalSeconds || g.MaxEvidenceAgeSeconds > 600 ||
		g.RecoverySuccesses < 1 || g.RecoverySuccesses > 10 {
		return errors.New("egressGuard probe interval/timeout/evidence/recovery bounds out of range")
	}
	return nil
}

const (
	egressStateUnknown   = "UNKNOWN"
	egressStateVerifying = "VERIFYING"
	egressStateHealthy   = "HEALTHY"
	egressStateBlocked   = "BLOCKED"
)

// egressUnverifiedError is the fail-closed refusal returned before any
// protected upstream is dialed. It carries bounded classification only —
// never request contents or credentials.
type egressUnverifiedError struct {
	state      string
	reason     string
	observedIP string
	ageSeconds float64
}

func (e *egressUnverifiedError) Error() string {
	return fmt.Sprintf("egress unverified state=%s reason=%s observedIP=%s age=%.1fs", e.state, e.reason, e.observedIP, e.ageSeconds)
}

type egressGuard struct {
	cfg                  egressGuardConfig
	allowed              map[string]bool
	protected            map[string]bool
	mu                   sync.Mutex
	state                string
	reason               string
	observedIP           string
	verifiedAt           time.Time
	consecutiveSuccesses int
	clock                func() time.Time
	dialer               *net.Dialer
	probeClient          *http.Client
	conns                map[*trackedConn]struct{}
	activeCancels        map[int64]context.CancelFunc
	nextTrackID          int64
	transports           map[*http.Transport]struct{}
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	started              bool
}

func newEgressGuard(cfg egressGuardConfig) *egressGuard {
	g := &egressGuard{
		cfg:           cfg,
		state:         egressStateUnknown,
		reason:        "unverified",
		clock:         time.Now,
		conns:         map[*trackedConn]struct{}{},
		activeCancels: map[int64]context.CancelFunc{},
		transports:    map[*http.Transport]struct{}{},
	}
	if cfg.Enabled {
		g.allowed = map[string]bool{}
		for _, ip := range cfg.AllowedIPv4s {
			g.allowed[ip] = true
		}
		g.protected = map[string]bool{}
		for _, name := range cfg.ProtectedProviders {
			g.protected[name] = true
		}
		g.dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		g.probeClient = &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if network == "tcp" {
						network = "tcp4"
					}
					return g.dialer.DialContext(ctx, network, addr)
				},
				TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
				DisableKeepAlives: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       time.Duration(cfg.ProbeTimeoutSeconds) * time.Second,
		}
	}
	return g
}

// protects reports whether this provider's egress is pinned. Nil-safe so
// test-constructed servers without a guard behave as unprotected.
func (g *egressGuard) protects(provider string) bool {
	return g != nil && g.cfg.Enabled && g.protected[provider]
}

func (g *egressGuard) check(provider string) error {
	if !g.protects(provider) {
		return nil
	}
	g.mu.Lock()
	err, toClose := g.checkLocked()
	g.mu.Unlock()
	closeIdleTransports(toClose)
	return err
}

// checkLocked reports nil only while HEALTHY with fresh evidence. Expired
// evidence is itself a transition away from HEALTHY and tears down in-flight
// streams before the error is returned. The transports it returns must be
// closed after g.mu is released.
func (g *egressGuard) checkLocked() (error, []*http.Transport) {
	if g.state == egressStateHealthy {
		age := g.clock().Sub(g.verifiedAt)
		if age >= 0 && age <= time.Duration(g.cfg.MaxEvidenceAgeSeconds)*time.Second {
			return nil, nil
		}
		g.consecutiveSuccesses = 0
		toClose := g.transitionLocked(egressStateVerifying, "stale_evidence")
		return &egressUnverifiedError{state: g.state, reason: g.reason, observedIP: g.observedIP, ageSeconds: g.evidenceAgeSeconds()}, toClose
	}
	return &egressUnverifiedError{state: g.state, reason: g.reason, observedIP: g.observedIP, ageSeconds: g.evidenceAgeSeconds()}, nil
}

func (g *egressGuard) evidenceAgeSeconds() float64 {
	if g.verifiedAt.IsZero() {
		return 0
	}
	age := g.clock().Sub(g.verifiedAt).Seconds()
	if age < 0 {
		return 0
	}
	return age
}

// transitionLocked records the new state and reason and, whenever HEALTHY is
// left, kills every tracked request context and connection. Callers hold g.mu.
// The transports it returns must have CloseIdleConnections called on them after
// g.mu is released: CloseIdleConnections synchronously closes idle trackedConns,
// and trackedConn.Close re-takes g.mu.
func (g *egressGuard) transitionLocked(state, reason string) []*http.Transport {
	if g.state == state && g.reason == reason {
		return nil
	}
	previous := g.state
	g.state = state
	g.reason = reason
	log.Printf("egress-guard transition state=%s reason=%s observedIP=%s previous=%s", state, reason, g.observedIP, previous)
	if previous != egressStateHealthy || state == egressStateHealthy {
		return nil
	}
	for _, cancel := range g.activeCancels {
		cancel()
	}
	for conn := range g.conns {
		// trackedConn.Close would re-take g.mu; close the raw conn and drop it.
		_ = conn.Conn.Close()
		delete(g.conns, conn)
	}
	return g.snapshotTransportsLocked()
}

func (g *egressGuard) snapshotTransportsLocked() []*http.Transport {
	transports := make([]*http.Transport, 0, len(g.transports))
	for transport := range g.transports {
		transports = append(transports, transport)
	}
	return transports
}

// closeIdleTransports drops idle pooled connections outside g.mu; the
// underlying trackedConn.Close re-takes the lock to unregister itself.
func closeIdleTransports(transports []*http.Transport) {
	for _, transport := range transports {
		transport.CloseIdleConnections()
	}
}

func (g *egressGuard) registerTransport(transport *http.Transport) {
	if g == nil || !g.cfg.Enabled || transport == nil {
		return
	}
	g.mu.Lock()
	g.transports[transport] = struct{}{}
	g.mu.Unlock()
}

// trackContext binds a protected request's lifetime to the guard: the child
// context is canceled the moment the guard leaves HEALTHY, so an SSE stream
// mid-flight dies with the exit instead of draining on the old route.
func (g *egressGuard) trackContext(ctx context.Context, provider string) (context.Context, func()) {
	if !g.protects(provider) {
		return ctx, nil
	}
	child, cancel := context.WithCancel(ctx)
	g.mu.Lock()
	g.nextTrackID++
	id := g.nextTrackID
	g.activeCancels[id] = cancel
	g.mu.Unlock()
	var once sync.Once
	return child, func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.activeCancels, id)
			g.mu.Unlock()
			cancel()
		})
	}
}

// finishAttempt keeps the tracked context alive for the whole response body
// (untrack fires on Body.Close) and releases it immediately on error.
func (g *egressGuard) finishAttempt(resp *http.Response, err error, release func()) (*http.Response, error) {
	if g == nil || release == nil {
		return resp, err
	}
	if err != nil || resp == nil || resp.Body == nil {
		release()
		return resp, err
	}
	resp.Body = &releaseReadCloser{ReadCloser: resp.Body, release: release}
	return resp, nil
}

func (g *egressGuard) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network == "tcp6" || network == "udp6" {
		return nil, &egressUnverifiedError{state: g.currentState(), reason: "ipv6_disallowed", observedIP: g.observedIPSnapshot(), ageSeconds: g.evidenceAgeSecondsSnapshot()}
	}
	if network == "tcp" {
		network = "tcp4"
	}
	g.mu.Lock()
	err, toClose := g.checkLocked()
	g.mu.Unlock()
	if err != nil {
		closeIdleTransports(toClose)
		return nil, err
	}
	conn, dialErr := g.dialer.DialContext(ctx, network, addr)
	if dialErr != nil {
		return nil, dialErr
	}
	tracked := &trackedConn{Conn: conn, guard: g}
	g.mu.Lock()
	err, toClose = g.checkLocked()
	if err != nil {
		g.mu.Unlock()
		_ = conn.Close()
		closeIdleTransports(toClose)
		return nil, err
	}
	g.conns[tracked] = struct{}{}
	g.mu.Unlock()
	closeIdleTransports(toClose)
	return tracked, nil
}

type trackedConn struct {
	net.Conn
	guard *egressGuard
	once  sync.Once
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.guard.mu.Lock()
		delete(c.guard.conns, c)
		c.guard.mu.Unlock()
	})
	return err
}

func (g *egressGuard) currentState() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state
}

func (g *egressGuard) observedIPSnapshot() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.observedIP
}

func (g *egressGuard) evidenceAgeSecondsSnapshot() float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.evidenceAgeSeconds()
}

// probeOnce runs one witness round and applies the verdict. Idle pooled
// connections close only after g.mu is released.
func (g *egressGuard) probeOnce(ctx context.Context) {
	observed, reason := g.probeIPv4(ctx)
	g.mu.Lock()
	var toClose []*http.Transport
	if observed == "" {
		g.consecutiveSuccesses = 0
		toClose = g.transitionLocked(egressStateBlocked, reason)
		g.mu.Unlock()
		closeIdleTransports(toClose)
		return
	}
	if !g.allowed[observed] {
		g.observedIP = observed
		g.consecutiveSuccesses = 0
		toClose = g.transitionLocked(egressStateBlocked, "unexpected_ip")
		g.mu.Unlock()
		closeIdleTransports(toClose)
		return
	}
	if g.state == egressStateHealthy && g.observedIP != observed {
		// Approved exit moved to another allowlisted address: refresh the
		// evidence and drop pooled conns so streams re-dial on the new route.
		g.observedIP = observed
		g.verifiedAt = g.clock()
		log.Printf("egress-guard approved exit changed observedIP=%s", observed)
		toClose = g.snapshotTransportsLocked()
		g.mu.Unlock()
		closeIdleTransports(toClose)
		return
	}
	g.observedIP = observed
	g.verifiedAt = g.clock()
	g.consecutiveSuccesses++
	if g.state != egressStateHealthy {
		if g.consecutiveSuccesses >= g.cfg.RecoverySuccesses {
			toClose = g.transitionLocked(egressStateHealthy, "")
		} else {
			toClose = g.transitionLocked(egressStateVerifying, "recovering")
		}
	}
	g.mu.Unlock()
	closeIdleTransports(toClose)
}

// probeIPv4 queries probe URLs in order and returns the first valid IPv4
// witness. Failure class is "probe_failed" (transport/status) unless any
// endpoint answered 200 with an unusable body, reported as "invalid_response".
func (g *egressGuard) probeIPv4(ctx context.Context) (string, string) {
	reason := "probe_failed"
	for _, raw := range g.cfg.ProbeURLs {
		ip, failure := g.fetchWitnessIP(ctx, raw)
		if failure == "" {
			return ip, ""
		}
		if failure == "invalid_response" {
			reason = failure
		}
	}
	return "", reason
}

func (g *egressGuard) fetchWitnessIP(ctx context.Context, raw string) (string, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", "probe_failed"
	}
	resp, err := g.probeClient.Do(req)
	if err != nil {
		return "", "probe_failed"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
		return "", "probe_failed"
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (16<<10)+1))
	if err != nil || len(body) > 16<<10 {
		return "", "invalid_response"
	}
	ip := parseWitnessIPv4(string(body))
	if ip == "" {
		return "", "invalid_response"
	}
	return ip, ""
}

// parseWitnessIPv4 accepts a Cloudflare-style "ip=<addr>" trace line or a
// bare single-IPv4 text body. IPv6 or malformed witnesses are rejected.
func parseWitnessIPv4(body string) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ip=") {
			continue
		}
		addr, err := netip.ParseAddr(strings.TrimSpace(strings.TrimPrefix(line, "ip=")))
		if err != nil || !addr.Is4() {
			return ""
		}
		return addr.String()
	}
	trimmed := strings.TrimSpace(body)
	if !strings.ContainsAny(trimmed, " \t\n\r") {
		if addr, err := netip.ParseAddr(trimmed); err == nil && addr.Is4() {
			return addr.String()
		}
	}
	return ""
}

func (g *egressGuard) start() {
	if g == nil || !g.cfg.Enabled {
		return
	}
	g.mu.Lock()
	if g.started {
		g.mu.Unlock()
		return
	}
	g.started = true
	ctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	toClose := g.transitionLocked(egressStateVerifying, "unverified")
	g.mu.Unlock()
	closeIdleTransports(toClose)
	g.wg.Add(1)
	go g.monitor(ctx)
}

func (g *egressGuard) stop() {
	if g == nil || !g.cfg.Enabled {
		return
	}
	g.mu.Lock()
	cancel := g.cancel
	g.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	g.wg.Wait()
}

func (g *egressGuard) monitor(ctx context.Context) {
	defer g.wg.Done()
	// Cold start: a fast burst so a healthy exit settles after exactly
	// recoverySuccesses consecutive passes instead of one full tick each.
	for i := 0; i < g.cfg.RecoverySuccesses; i++ {
		if ctx.Err() != nil {
			return
		}
		g.probeOnce(ctx)
		g.mu.Lock()
		healthy := g.state == egressStateHealthy
		g.mu.Unlock()
		if healthy || i+1 == g.cfg.RecoverySuccesses {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
	ticker := time.NewTicker(time.Duration(g.cfg.ProbeIntervalSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.probeOnce(ctx)
		}
	}
}

func (g *egressGuard) status() map[string]any {
	if g == nil || !g.cfg.Enabled {
		return map[string]any{"enabled": false}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	verifiedAt := ""
	if !g.verifiedAt.IsZero() {
		verifiedAt = g.verifiedAt.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{
		"enabled":               true,
		"state":                 g.state,
		"reason":                g.reason,
		"observedIP":            g.observedIP,
		"protectedProviders":    append([]string(nil), g.cfg.ProtectedProviders...),
		"verifiedAt":            verifiedAt,
		"ageSeconds":            g.evidenceAgeSeconds(),
		"consecutiveSuccesses":  g.consecutiveSuccesses,
		"maxEvidenceAgeSeconds": g.cfg.MaxEvidenceAgeSeconds,
	}
}
