package main

import (
	"crypto/subtle"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
)

// remoteTokenHeader carries the shared secret for clients of a proxy that
// fronts this one; Claude Code clients can send it as their API key instead.
const remoteTokenHeader = "X-Proxy-Token"

type remoteClientsDefinition struct {
	TokenFile string `json:"tokenFile"`
	// Listen names loopback listeners fronted by a tailnet reverse proxy
	// (Tailscale Serve): their connections look local but are not.
	Listen []string `json:"listen,omitempty"`
}

// loadRemoteClientToken reads the shared secret once at startup. A missing or
// empty secret leaves remote clients locked out, never let in.
func loadRemoteClientToken(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	token := strings.TrimSpace(string(data))
	if err != nil || token == "" {
		log.Printf("remote client token unreadable path=%q: remote requests are refused until it is fixed", path)
		return ""
	}
	return token
}

func (s *proxyServer) remoteClientRequest(r *http.Request) bool {
	if s.remoteListenPorts[requestListenerPort(r)] {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return err != nil || ip == nil || !ip.IsLoopback()
}

// remoteClientGuard requires the shared secret from every client that is not
// on this machine, except for health probes. The secret is removed before the
// request is routed, so no upstream provider ever receives it.
func (s *proxyServer) remoteClientGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presented := r.Header.Get(remoteTokenHeader)
		r.Header.Del(remoteTokenHeader)
		if s.cfg.RemoteTokenFile == "" || !s.remoteClientRequest(r) || r.URL.Path == "/health" || r.URL.Path == "/api/hello" {
			next.ServeHTTP(w, r)
			return
		}
		header := ""
		if presented == "" {
			if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				presented, header = bearer, "Authorization"
			} else if key := r.Header.Get("X-Api-Key"); key != "" {
				presented, header = key, "X-Api-Key"
			}
		}
		if s.remoteToken == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(s.remoteToken)) != 1 {
			writeAPIError(w, http.StatusUnauthorized, "authentication_error", "remote clients must send the proxy token")
			return
		}
		if header != "" {
			r.Header.Del(header)
		}
		next.ServeHTTP(w, r)
	})
}
