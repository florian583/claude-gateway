package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const syntheticRemoteToken = "synthetic-remote-token"

func remoteClientFixture(t *testing.T, tokenFile string) (*proxyServer, *[]http.Header, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var seen []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, testMessageResponse)
	}))
	t.Cleanup(upstream.Close)
	f := testConfig(upstream.URL, "anthropic")
	f.RemoteClients = &remoteClientsDefinition{TokenFile: tokenFile, Listen: []string{"127.0.0.1:48108"}}
	return testProxy(t, compileFixture(t, f)), &seen, &mu
}

func remoteRequest(path, remoteAddr, localAddr string, headers map[string]string) *http.Request {
	r := httptest.NewRequest("POST", path, strings.NewReader(plainTestRequest))
	if path == "/health" {
		r = httptest.NewRequest("GET", path, nil)
	}
	r.RemoteAddr = remoteAddr
	if localAddr != "" {
		local, _ := net.ResolveTCPAddr("tcp", localAddr)
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, local))
	}
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	return r
}

func TestRemoteClientsNeedTheProxyToken(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(syntheticRemoteToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, seen, mu := remoteClientFixture(t, tokenFile)
	handler := s.remoteClientGuard(s.handler())
	for _, tc := range []struct {
		name       string
		remote     string
		local      string
		headers    map[string]string
		path       string
		wantStatus int
	}{
		{"local_without_token", "127.0.0.1:5000", "127.0.0.1:48104", nil, "/v1/messages", http.StatusOK},
		{"tailnet_without_token", "100.64.0.9:5000", "100.102.0.1:48104", nil, "/v1/messages", http.StatusUnauthorized},
		{"tailnet_wrong_token", "100.64.0.9:5000", "100.102.0.1:48104", map[string]string{remoteTokenHeader: "wrong"}, "/v1/messages", http.StatusUnauthorized},
		{"tailnet_header_token", "100.64.0.9:5000", "100.102.0.1:48104", map[string]string{remoteTokenHeader: syntheticRemoteToken}, "/v1/messages", http.StatusOK},
		{"tailnet_bearer_token", "100.64.0.9:5000", "100.102.0.1:48104", map[string]string{"Authorization": "Bearer " + syntheticRemoteToken}, "/v1/messages", http.StatusOK},
		{"tailnet_api_key_token", "100.64.0.9:5000", "100.102.0.1:48104", map[string]string{"X-Api-Key": syntheticRemoteToken}, "/v1/messages", http.StatusOK},
		{"serve_listener_without_token", "127.0.0.1:5000", "127.0.0.1:48108", nil, "/v1/messages", http.StatusUnauthorized},
		{"serve_listener_with_token", "127.0.0.1:5000", "127.0.0.1:48108", map[string]string{remoteTokenHeader: syntheticRemoteToken}, "/v1/messages", http.StatusOK},
		{"tailnet_health_probe", "100.64.0.9:5000", "100.102.0.1:48104", nil, "/health", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, remoteRequest(tc.path, tc.remote, tc.local, tc.headers))
			if out.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", out.Code, tc.wantStatus, out.Body.String())
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	for _, header := range *seen {
		if strings.Contains(header.Get(remoteTokenHeader)+header.Get("Authorization")+header.Get("X-Api-Key"), syntheticRemoteToken) {
			t.Fatalf("proxy token reached an upstream: %v", header)
		}
	}
}

func TestUnreadableRemoteTokenLocksRemoteClientsOut(t *testing.T) {
	s, _, _ := remoteClientFixture(t, filepath.Join(t.TempDir(), "missing"))
	handler := s.remoteClientGuard(s.handler())
	remote := httptest.NewRecorder()
	handler.ServeHTTP(remote, remoteRequest("/v1/messages", "100.64.0.9:5000", "100.102.0.1:48104", map[string]string{remoteTokenHeader: ""}))
	local := httptest.NewRecorder()
	handler.ServeHTTP(local, remoteRequest("/v1/messages", "127.0.0.1:5000", "127.0.0.1:48104", nil))
	if remote.Code != http.StatusUnauthorized || local.Code != http.StatusOK {
		t.Fatalf("remote=%d local=%d", remote.Code, local.Code)
	}
}

func TestRemoteClientsConfigValidation(t *testing.T) {
	for name, rc := range map[string]*remoteClientsDefinition{
		"relative_token_file": {TokenFile: "token"},
		"tailnet_listener":    {TokenFile: "/tmp/token", Listen: []string{"100.64.0.1:48108"}},
		"duplicate_listener":  {TokenFile: "/tmp/token", Listen: []string{"127.0.0.1:48109"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := testConfig("http://127.0.0.1:1", "anthropic")
			f.Listen = "127.0.0.1:48109"
			f.RemoteClients = rc
			body, _ := json.Marshal(f)
			if _, err := decodeFileConfig(filepath.Join(t.TempDir(), "config.json"), body); err == nil {
				t.Fatal("invalid remoteClients accepted")
			}
		})
	}
}
