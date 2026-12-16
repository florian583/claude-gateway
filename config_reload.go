package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// configWatchInterval is the polling period for the config file hash watcher.
// A variable (not a const) so tests can shrink it.
var configWatchInterval = 5 * time.Second

// liveRuntime is one immutable generation of the serving configuration: the
// proxyServer plus the per-listener handlers built once at swap time and the
// cancel hook for its background monitors.
type liveRuntime struct {
	server         *proxyServer
	mainHandler    http.Handler
	rigHandler     http.Handler
	scopedHandlers map[string]http.Handler // keyed by sc.Listen
	cancel         context.CancelFunc
}

// reloadableProxy fronts every listener. HTTP handlers are swapped
// atomically, so in-flight requests keep running on the runtime that accepted
// them while new requests see the freshly validated config.
type reloadableProxy struct {
	configPath string
	parentCtx  context.Context

	reloadMu    sync.Mutex // serializes concurrent reload attempts
	current     atomic.Pointer[liveRuntime]
	lastHash    [32]byte
	reloadCount atomic.Int64

	metaMu          sync.Mutex
	lastReloadAt    time.Time
	lastReloadError string
}

type reloadResult struct {
	Reloaded    bool   `json:"reloaded"`
	ReloadCount int64  `json:"reloadCount"`
	Reason      string `json:"reason,omitempty"`
}

func startRuntimeMonitors(ctx context.Context, s *proxyServer) {
	s.egressGuard.start()
	go s.monitorOllamaUsage(ctx)
	go s.monitorClineUsage(ctx)
	go s.monitorProfileCredentials(ctx)
	go s.monitorConfiguredBrowserUsage(ctx)
	go s.monitorClaudeUsage(ctx)
}

func newLiveRuntime(parentCtx context.Context, server *proxyServer) *liveRuntime {
	rt := &liveRuntime{
		server:         server,
		mainHandler:    server.remoteClientGuard(server.handler()),
		rigHandler:     server.rigHandler(),
		scopedHandlers: map[string]http.Handler{},
	}
	for _, sc := range server.cfg.ScopedListeners {
		rt.scopedHandlers[sc.Listen] = server.scopedListenerHandler(sc)
	}
	rtCtx, rtCancel := context.WithCancel(parentCtx)
	rt.cancel = rtCancel
	startRuntimeMonitors(rtCtx, server)
	return rt
}

func hashFile(path string) ([32]byte, bool) {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return [32]byte{}, false
	}
	return sha256.Sum256(b), true
}

func newReloadableProxy(parentCtx context.Context, configPath string, initial *proxyServer) (*reloadableProxy, error) {
	if initial == nil {
		return nil, errors.New("reloadable proxy requires an initial server")
	}
	r := &reloadableProxy{configPath: configPath, parentCtx: parentCtx}
	if hash, ok := hashFile(configPath); ok {
		r.lastHash = hash
	}
	initial.reloadStatusFn = r.reloadStatus
	r.current.Store(newLiveRuntime(parentCtx, initial))
	return r, nil
}

func (r *reloadableProxy) setReloadError(err error) {
	r.metaMu.Lock()
	r.lastReloadError = err.Error()
	r.metaMu.Unlock()
}

func (r *reloadableProxy) reloadStatus() map[string]any {
	r.metaMu.Lock()
	defer r.metaMu.Unlock()
	out := map[string]any{"count": r.reloadCount.Load()}
	if !r.lastReloadAt.IsZero() {
		out["lastReloadAt"] = r.lastReloadAt.UTC().Format(time.RFC3339)
	}
	if r.lastReloadError != "" {
		out["lastError"] = r.lastReloadError
	}
	return out
}

// restartRequiredDiff returns a non-empty reason when the new config changed
// a listener bind or state path that cannot move without a process restart.
// Everything else (chains, models, pools, providers, thresholds) is
// hot-reloadable.
func restartRequiredDiff(oldCfg, newCfg config) string {
	if oldCfg.Listen != newCfg.Listen {
		return "listen address changed"
	}
	if !equalStrings(oldCfg.AlsoListen, newCfg.AlsoListen) {
		return "alsoListen changed"
	}
	if !equalStrings(oldCfg.RemoteListen, newCfg.RemoteListen) {
		return "remoteListen changed"
	}
	if oldCfg.RigListen != newCfg.RigListen {
		return "rigListen changed"
	}
	if oldCfg.Metrics.Path != newCfg.Metrics.Path {
		return "metrics path changed"
	}
	oldScoped := map[string]bool{}
	for _, sc := range oldCfg.ScopedListeners {
		oldScoped[sc.Listen] = true
	}
	newScoped := map[string]bool{}
	for _, sc := range newCfg.ScopedListeners {
		newScoped[sc.Listen] = true
	}
	if len(oldScoped) != len(newScoped) {
		return "scopedListeners changed"
	}
	for listen := range newScoped {
		if !oldScoped[listen] {
			return "scopedListeners changed"
		}
	}
	oldDef, newDef := oldCfg.Definition, newCfg.Definition
	if oldDef == nil || newDef == nil {
		if (oldDef == nil) != (newDef == nil) {
			return "config definition presence changed"
		}
		return ""
	}
	if oldDef.StateDir != newDef.StateDir {
		return "stateDir changed"
	}
	if oldDef.AllowNonLoopbackListen != newDef.AllowNonLoopbackListen {
		return "allowNonLoopbackListen changed"
	}
	if (oldDef.RemoteClients == nil) != (newDef.RemoteClients == nil) {
		return "remoteClients changed"
	}
	return ""
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// carryOverRuntimeState moves data-only runtime snapshots from the outgoing
// server into the incoming one. Mutexes are never copied; every copy happens
// under the owning mutex on both sides.
func carryOverRuntimeState(prev, next *proxyServer) {
	prev.claudeUse.mu.Lock()
	snapshots := make(map[string]claudeUsageSnapshot, len(prev.claudeUse.snapshots))
	for key, snapshot := range prev.claudeUse.snapshots {
		snapshots[key] = snapshot
	}
	workerHistory := make(map[string][]claudeUsageSnapshot, len(prev.claudeUse.workerHistory))
	for key, history := range prev.claudeUse.workerHistory {
		workerHistory[key] = append([]claudeUsageSnapshot(nil), history...)
	}
	prev.claudeUse.mu.Unlock()
	next.claudeUse.mu.Lock()
	next.claudeUse.snapshots = snapshots
	next.claudeUse.workerHistory = workerHistory
	next.claudeUse.mu.Unlock()

	prev.claudeAccountMu.Lock()
	accounts := make(map[string]claudeAccountSticky, len(prev.claudeAccounts))
	for key, sticky := range prev.claudeAccounts {
		accounts[key] = sticky
	}
	pins := make(map[string]persistedAccountPin, len(prev.claudePersistentPins))
	for key, pin := range prev.claudePersistentPins {
		pins[key] = pin
	}
	prev.claudeAccountMu.Unlock()
	next.claudeAccountMu.Lock()
	next.claudeAccounts = accounts
	next.claudePersistentPins = pins
	next.claudeAccountMu.Unlock()

	// Cooldown/block state: providerStates (keyed by providerRuntimeState, a
	// plain data struct) and providerState (routingState: outages + browser).
	prev.providerStateMu.Lock()
	states := make(map[string]providerRuntimeState, len(prev.providerStates))
	for key, state := range prev.providerStates {
		info := state
		if state.RateLimitInfo != nil {
			info.RateLimitInfo = make(map[string]string, len(state.RateLimitInfo))
			for k, v := range state.RateLimitInfo {
				info.RateLimitInfo[k] = v
			}
		}
		states[key] = info
	}
	prev.providerStateMu.Unlock()
	next.providerStateMu.Lock()
	next.providerStates = states
	next.providerStateMu.Unlock()

	prev.providerState.mu.Lock()
	outages := make(map[string]outageEvidence, len(prev.providerState.outages))
	for key, outage := range prev.providerState.outages {
		outages[key] = outage
	}
	browser := make(map[string]cachedBrowserUsage, len(prev.providerState.browser))
	for key, cached := range prev.providerState.browser {
		browser[key] = cached
	}
	prev.providerState.mu.Unlock()
	next.providerState.mu.Lock()
	next.providerState.outages = outages
	next.providerState.browser = browser
	next.providerState.mu.Unlock()
}

func (r *reloadableProxy) Reload() (reloadResult, error) {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	prev := r.current.Load()
	body, err := os.ReadFile(r.configPath)
	if err != nil {
		r.setReloadError(err)
		return reloadResult{}, fmt.Errorf("config reload read: %w", err)
	}
	newCfg, err := loadConfigFile(r.configPath)
	if err != nil {
		r.setReloadError(err)
		log.Printf("config reload refused: %v", err)
		return reloadResult{}, fmt.Errorf("config reload invalid: %w", err)
	}
	if reason := restartRequiredDiff(prev.server.cfg, newCfg); reason != "" {
		err := fmt.Errorf("config reload requires restart: %s", reason)
		r.setReloadError(err)
		log.Printf("config reload refused: %v", err)
		return reloadResult{}, err
	}
	nextServer, err := newProxyServerWithShared(newCfg, &sharedRuntimeLogs{
		metrics:      prev.server.metrics,
		events:       prev.server.events,
		usageHistory: prev.server.usageHistory,
	})
	if err != nil {
		r.setReloadError(err)
		return reloadResult{}, fmt.Errorf("config reload build: %w", err)
	}
	carryOverRuntimeState(prev.server, nextServer)
	nextServer.reloadStatusFn = r.reloadStatus
	nextRT := newLiveRuntime(r.parentCtx, nextServer)
	r.metaMu.Lock()
	r.lastHash = sha256.Sum256(body)
	r.lastReloadAt = time.Now().UTC()
	r.lastReloadError = ""
	r.metaMu.Unlock()
	count := r.reloadCount.Add(1)
	r.current.Store(nextRT)
	log.Printf("config hot-reloaded providers=%d models=%d chains=%d reloadCount=%d",
		len(newCfg.Providers), len(newCfg.Models), len(newCfg.Chains), count)
	prev.cancel()
	prev.server.egressGuard.stop()
	go retireRuntime(prev)
	return reloadResult{Reloaded: true, ReloadCount: count}, nil
}

// retireRuntime lets in-flight requests on the outgoing server finish, then
// releases its transports and pin writer. Bounded to 5 minutes so a stuck
// stream cannot leak the old generation forever.
func retireRuntime(prev *liveRuntime) {
	deadline := time.Now().Add(5 * time.Minute)
	for prev.server.activeRequests.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
	}
	for _, transport := range prev.server.transports {
		transport.CloseIdleConnections()
	}
	if err := prev.server.closeClaudeAccountPins(); err != nil {
		log.Printf("config reload: closing previous account pins: %v", err)
	}
}

func isLoopbackRemoteAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (r *reloadableProxy) writeReloadResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// MainHandler serves the management endpoint POST /reload on loopback only,
// then delegates everything else to the current runtime generation.
func (r *reloadableProxy) MainHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Path == "/reload" {
			if !isLoopbackRemoteAddr(req.RemoteAddr) {
				r.writeReloadResponse(w, http.StatusForbidden,
					map[string]any{"error": "reload is loopback-only"})
				return
			}
			result, err := r.Reload()
			if err != nil {
				r.writeReloadResponse(w, http.StatusBadRequest,
					map[string]any{"error": err.Error()})
				return
			}
			r.writeReloadResponse(w, http.StatusOK, result)
			return
		}
		r.current.Load().mainHandler.ServeHTTP(w, req)
	})
}

func (r *reloadableProxy) RigHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.current.Load().rigHandler.ServeHTTP(w, req)
	})
}

func (r *reloadableProxy) ScopedHandler(listenAddr string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rt := r.current.Load()
		if handler, ok := rt.scopedHandlers[listenAddr]; ok {
			handler.ServeHTTP(w, req)
			return
		}
		writeAPIError(w, http.StatusNotFound, "invalid_request_error", "scoped listener removed by reload")
	})
}

// watchConfigFile polls the config file hash and reloads on change. Empty or
// unparseable JSON is skipped here; Reload still re-validates atomically.
func (r *reloadableProxy) watchConfigFile(ctx context.Context) {
	if r.configPath == "" {
		return
	}
	ticker := time.NewTicker(configWatchInterval)
	defer ticker.Stop()
	var lastFailedHash [32]byte
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		body, err := os.ReadFile(r.configPath)
		if err != nil || len(body) == 0 || !json.Valid(body) {
			continue
		}
		sum := sha256.Sum256(body)
		r.metaMu.Lock()
		same := sum == r.lastHash
		r.metaMu.Unlock()
		if same || sum == lastFailedHash {
			continue
		}
		if _, err := r.Reload(); err != nil {
			lastFailedHash = sum
			log.Printf("config file watch: %v", err)
		} else {
			lastFailedHash = [32]byte{}
		}
	}
}
