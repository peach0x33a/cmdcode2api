package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cmdcode2api/internal/web"
)

func TestWebUIServedUnderWebuiPathOnly(t *testing.T) {
	cfg := &Config{APIKey: "secret"}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", handleModels(cfg))
	mux.HandleFunc("/webui", web.Handler())
	mux.HandleFunc("/webui/", web.Handler())
	handler := corsMiddleware(authMiddleware(cfg, nil)(mux))

	// /webui is public and serves the embedded HTML.
	req := httptest.NewRequest(http.MethodGet, "/webui", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/webui status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("/webui content-type = %q", ct)
	}

	// Unknown UI sub-paths keep their 404.
	req = httptest.NewRequest(http.MethodGet, "/webui/nope.js", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/webui/nope.js status = %d, want 404", rec.Code)
	}

	// The root path stays API territory and still requires the bearer token.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/ status = %d, want 401", rec.Code)
	}

	// /v1/models keeps requiring the bearer token.
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/models status = %d, want 401", rec.Code)
	}
}

func TestAuthMiddlewareRejectsMissingTokenWithCorsHeaders(t *testing.T) {
	cfg := &Config{APIKey: "secret"}
	handler := corsMiddleware(authMiddleware(cfg, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called")
	})))

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("missing cors header")
	}
}

func TestCorsPreflightBypassesAuth(t *testing.T) {
	cfg := &Config{APIKey: "secret"}
	handler := corsMiddleware(authMiddleware(cfg, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be called")
	})))

	req := httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestAuthMiddlewareNoAuthBypassesAuth(t *testing.T) {
	t.Run("legacy nil pool without auth header", func(t *testing.T) {
		cfg := &Config{APIKey: "secret", NoAuth: true}
		called := false
		handler := authMiddleware(cfg, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			if got := clientKeyIDFrom(r.Context()); got != noAuthClientKeyID {
				t.Fatalf("clientKeyID = %q, want %q", got, noAuthClientKeyID)
			}
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if !called || rec.Code != http.StatusOK {
			t.Fatalf("called=%v status=%d, want true and 200", called, rec.Code)
		}
	})

	t.Run("key pool skips lookup even with valid or invalid bearer token", func(t *testing.T) {
		pool := NewClientKeyPool(nil)
		k, err := pool.Add("default", "ccgw-valid", true)
		if err != nil {
			t.Fatalf("pool.Add: %v", err)
		}
		cfg := &Config{NoAuth: true}
		handler := authMiddleware(cfg, pool)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := clientKeyIDFrom(r.Context()); got != noAuthClientKeyID {
				t.Fatalf("clientKeyID = %q, want %q", got, noAuthClientKeyID)
			}
			w.WriteHeader(http.StatusOK)
		}))

		for _, authHeader := range []string{"", "Bearer ccgw-valid", "Bearer wrong"} {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			if authHeader != "" {
				req.Header.Set("Authorization", authHeader)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("authHeader=%q status=%d, want 200", authHeader, rec.Code)
			}
		}
		if k.View().LastUsedAt != nil {
			t.Fatal("RecordUsed should not be called when no-auth is enabled")
		}
	})

	t.Run("runtime flag bypasses auth without setting persisted NoAuth", func(t *testing.T) {
		cfg := &Config{APIKey: "secret", noAuthRuntime: true}
		handler := authMiddleware(cfg, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d, want 200", rec.Code)
		}
		if cfg.NoAuth {
			t.Fatal("persisted NoAuth should remain false")
		}
	})

	t.Run("nil config with key pool keeps auth enabled", func(t *testing.T) {
		pool := NewClientKeyPool([]ClientKeyConfig{{Name: "default", Key: "ccgw-valid"}})
		handler := authMiddleware(nil, pool)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("handler should not be called")
		}))

		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d, want 401", rec.Code)
		}
	})
}

func TestCorsMiddlewareDisabledInNoAuthMode(t *testing.T) {
	innerCalled := false
	handler := corsMiddlewareWithOptions(true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		innerCalled = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !innerCalled || rec.Code != http.StatusOK {
		t.Fatalf("GET innerCalled=%v status=%d, want true and 200", innerCalled, rec.Code)
	}
	for _, h := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
	} {
		if got := rec.Header().Get(h); got != "" {
			t.Fatalf("GET %s = %q, want empty in no-auth mode", h, got)
		}
	}

	innerCalled = false
	req = httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if innerCalled || rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS innerCalled=%v status=%d, want false and 204", innerCalled, rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("OPTIONS Access-Control-Allow-Origin = %q, want empty in no-auth mode", got)
	}
}

func TestValidateNoAuthHost(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		wantErr bool
	}{
		{name: "auth enabled allows any host", cfg: &Config{Host: "0.0.0.0"}},
		{name: "no-auth config allows localhost", cfg: &Config{Host: "localhost", NoAuth: true}},
		{name: "no-auth config allows uppercase trimmed localhost", cfg: &Config{Host: " LocalHost ", NoAuth: true}},
		{name: "no-auth config allows 127.0.0.1", cfg: &Config{Host: "127.0.0.1", NoAuth: true}},
		{name: "no-auth runtime allows localhost", cfg: &Config{Host: "localhost", noAuthRuntime: true}},
		{name: "no-auth rejects 0.0.0.0", cfg: &Config{Host: "0.0.0.0", NoAuth: true}, wantErr: true},
		{name: "no-auth rejects ::", cfg: &Config{Host: "::", NoAuth: true}, wantErr: true},
		{name: "no-auth rejects ::1 without override", cfg: &Config{Host: "::1", NoAuth: true}, wantErr: true},
		{name: "no-auth rejects 127.0.0.2 without override", cfg: &Config{Host: "127.0.0.2", NoAuth: true}, wantErr: true},
		{name: "no-auth rejects lan ip without override", cfg: &Config{Host: "192.168.1.10", NoAuth: true}, wantErr: true},
		{name: "no-auth rejects empty host", cfg: &Config{Host: "", NoAuth: true}, wantErr: true},
		{name: "no-auth runtime rejects 0.0.0.0 without override", cfg: &Config{Host: "0.0.0.0", noAuthRuntime: true}, wantErr: true},
		{name: "override allows 0.0.0.0", cfg: &Config{Host: "0.0.0.0", NoAuth: true, allowRemoteNoAuth: true}},
		{name: "override allows ::1", cfg: &Config{Host: "::1", noAuthRuntime: true, allowRemoteNoAuth: true}},
		{name: "override allows lan ip", cfg: &Config{Host: "192.168.1.10", noAuthRuntime: true, allowRemoteNoAuth: true}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateNoAuthHost(tc.cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateNoAuthHost(%+v) err=%v, wantErr=%v", tc.cfg, err, tc.wantErr)
			}
		})
	}
}

func TestRunServerRejectsNonLocalNoAuth(t *testing.T) {
	cfg := &Config{Host: "0.0.0.0", Port: 11434, NoAuth: true}
	cc := NewCCClientWithPool(NewAccountPool(nil), "http://127.0.0.1:1")
	err := runServer(cc, cfg, &UsageTracker{}, newLogRing())
	if err == nil {
		t.Fatal("expected runServer to reject no-auth on 0.0.0.0 without --allow-remote-no-auth")
	}
	if !strings.Contains(err.Error(), "--allow-remote-no-auth") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAvailableModelsUsesCatalog(t *testing.T) {
	modelCatalog = []ModelInfo{
		{ID: "test-model-1", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
		{ID: "test-model-2", Object: "model", Created: 1700000000, OwnedBy: "commandcode"},
	}

	models := availableModels()
	if len(models) != len(modelCatalog) {
		t.Fatalf("models len = %d, catalog len = %d", len(models), len(modelCatalog))
	}
	if models[0] != modelCatalog[0].ID {
		t.Fatalf("first model = %q", models[0])
	}
}

func TestStatusRecorderCapturesExplicitAndImplicitStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	status, wrapped := newStatusRecorder(rec)

	wrapped.WriteHeader(http.StatusNoContent)
	wrapped.WriteHeader(http.StatusInternalServerError)
	if status.status != http.StatusNoContent {
		t.Fatalf("status = %d", status.status)
	}

	rec = httptest.NewRecorder()
	status, wrapped = newStatusRecorder(rec)
	if _, err := wrapped.Write([]byte("ok")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if status.status != http.StatusOK {
		t.Fatalf("implicit status = %d", status.status)
	}
	if status.bytes != 2 {
		t.Fatalf("bytes = %d", status.bytes)
	}
}

func TestReasoningEffortLogValue(t *testing.T) {
	for _, tt := range []struct {
		name      string
		requested string
		forwarded string
		want      string
	}{
		{name: "omitted", requested: "", forwarded: "", want: "default"},
		{name: "direct", requested: "high", forwarded: "high", want: "high"},
		{name: "case and space", requested: " High ", forwarded: "high", want: "high"},
		{name: "none alias", requested: "none", forwarded: "off", want: "off (requested none)"},
		{name: "minimal alias", requested: "minimal", forwarded: "low", want: "low (requested minimal)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := reasoningEffortLogValue(tt.requested, tt.forwarded); got != tt.want {
				t.Fatalf("reasoningEffortLogValue(%q, %q) = %q, want %q", tt.requested, tt.forwarded, got, tt.want)
			}
		})
	}
}

func TestFormatHTTPLogSanitizesControlCharacters(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	line := formatHTTPLog(http.MethodGet, "/safe\n\x1b[31mforged", http.StatusOK, 2*time.Millisecond, "127.0.0.1:12345")
	if strings.Contains(line, "\n") || strings.Contains(line, "\x1b[") {
		t.Fatalf("log contains raw control characters: %q", line)
	}
	if !strings.Contains(line, `\n`) || !strings.Contains(line, `\x1b`) {
		t.Fatalf("log did not escape control characters: %q", line)
	}
}

func TestLoggingMiddlewareLogsMethodPathStatusAndDuration(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	oldWriter := log.Writer()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(oldWriter)

	handler := loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "nope")
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	line := buf.String()
	for _, want := range []string{"[HTTP]", "GET", "/v1/models", "401", "127.0.0.1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log %q missing %q", line, want)
		}
	}
	if strings.Contains(line, "\x1b[") {
		t.Fatalf("NO_COLOR log contains ANSI sequence: %q", line)
	}
}

func TestLoggingMiddlewareLogsForwardedClientIP(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	oldWriter := log.Writer()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(oldWriter)

	handler := loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:11434"
	req.Header.Set("CF-Connecting-IP", "203.0.113.18")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	line := buf.String()
	if !strings.Contains(line, "203.0.113.18") {
		t.Fatalf("log %q missing forwarded client IP", line)
	}
	if strings.Contains(line, "127.0.0.1") {
		t.Fatalf("log %q contains proxy IP", line)
	}
}

func TestLoggingMiddlewareSkipsHealth(t *testing.T) {
	oldWriter := log.Writer()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(oldWriter)

	handler := loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if buf.Len() != 0 {
		t.Fatalf("health log = %q", buf.String())
	}
}

func TestRequestClientIPUsesCloudflareHeaderThroughLoopbackProxy(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:11434"
	req.Header.Set("CF-Connecting-IP", "203.0.113.8")
	req.Header.Set("X-Forwarded-For", "198.51.100.4, 203.0.113.8")

	if got := requestClientIP(req); got != "203.0.113.8" {
		t.Fatalf("client IP = %q, want 203.0.113.8", got)
	}
}

func TestRequestClientIPFallsBackThroughTrustedHeaders(t *testing.T) {
	tests := []struct {
		name string
		cf   string
		xff  string
		real string
		want string
	}{
		{name: "xff takes rightmost entry", xff: "198.51.100.7, 203.0.113.9", want: "203.0.113.9"},
		{name: "xff ignores forged leftmost entries", xff: "6.6.6.6, 6.6.6.7, 203.0.113.9", want: "203.0.113.9"},
		{name: "real ip", real: "2001:db8::7", want: "2001:db8::7"},
		{name: "invalid headers", cf: "not-an-ip", xff: "bad, also-bad", real: "bad", want: "127.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "127.0.0.1:11434"
			req.Header.Set("CF-Connecting-IP", tt.cf)
			req.Header.Set("X-Forwarded-For", tt.xff)
			req.Header.Set("X-Real-IP", tt.real)
			if got := requestClientIP(req); got != tt.want {
				t.Fatalf("client IP = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRequestClientIPIgnoresHeadersFromDirectPeer(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.20:443"
	req.Header.Set("CF-Connecting-IP", "203.0.113.8")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set("X-Real-IP", "203.0.113.10")

	if got := requestClientIP(req); got != "198.51.100.20" {
		t.Fatalf("client IP = %q, want 198.51.100.20", got)
	}
}

// An appending proxy keeps client-supplied XFF entries on the left, so the
// rate-limit key must come from the entry the proxy itself appended.
func TestRequestClientIPRateLimitKeySurvivesForgedXFFChain(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:11434"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8, 198.51.100.77")

	if got := requestClientIP(req); got != "198.51.100.77" {
		t.Fatalf("client IP = %q, want 198.51.100.77", got)
	}
}

func TestRequestClientIPHandlesLoopbackIPv6(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "[::1]:11434"
	req.Header.Set("CF-Connecting-IP", "2001:db8::8")

	if got := requestClientIP(req); got != "2001:db8::8" {
		t.Fatalf("client IP = %q, want 2001:db8::8", got)
	}
}

func TestWebToolRoutesMountedBehindAuthMiddleware(t *testing.T) {
	var upstreamPaths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamPaths = append(upstreamPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"path":"`+r.URL.Path+`"}`)
	}))
	t.Cleanup(upstream.Close)

	cfg := &Config{APIKey: "client-secret"}
	pool := NewAccountPool(nil)
	_, _ = pool.Add("main", "cc-upstream-key", true)
	cc := NewCCClientWithPool(pool, upstream.URL)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/web-search", handleWebSearch(cc))
	mux.HandleFunc("POST /v1/web-fetch", handleWebFetch(cc))
	handler := corsMiddleware(authMiddleware(cfg, nil)(mux))

	// Unauthenticated requests are rejected by authMiddleware.
	for _, path := range []string{"/v1/web-search", "/v1/web-fetch"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth POST %s status = %d, want 401", path, rec.Code)
		}
	}

	// Authenticated GET is rejected with 405 Method Not Allowed.
	req := httptest.NewRequest(http.MethodGet, "/v1/web-search", nil)
	req.Header.Set("Authorization", "Bearer client-secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /v1/web-search status = %d, want 405", rec.Code)
	}

	// Authenticated POST /v1/web-search forwards to upstream /v1/web-search.
	req = httptest.NewRequest(http.MethodPost, "/v1/web-search", strings.NewReader(`{"query":"golang"}`))
	req.Header.Set("Authorization", "Bearer client-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/web-search status = %d, body=%s", rec.Code, rec.Body.String())
	}

	// Authenticated POST /v1/web-fetch forwards to upstream /v1/web-fetch.
	req = httptest.NewRequest(http.MethodPost, "/v1/web-fetch", strings.NewReader(`{"url":"https://example.com","format":"markdown"}`))
	req.Header.Set("Authorization", "Bearer client-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/web-fetch status = %d, body=%s", rec.Code, rec.Body.String())
	}

	if len(upstreamPaths) != 2 || upstreamPaths[0] != "/v1/web-search" || upstreamPaths[1] != "/v1/web-fetch" {
		t.Fatalf("upstreamPaths = %v, want [/v1/web-search /v1/web-fetch]", upstreamPaths)
	}
}

func TestCatalogRefreshLoopUsesFirstEnabledAccountAndStopsOnCancel(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer enabled-key" {
			t.Errorf("unexpected auth header %q", r.Header.Get("Authorization"))
		}
		hits.Add(1)
		w.Header().Set("ETag", `"v1"`)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{"id": "deepseek/deepseek-v4-flash"},
			},
		})
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(func() { setModelCatalog(nil) })

	cfg := &Config{}
	cfg.SetUpstreamBaseURL(upstream.URL)
	pool := NewAccountPool(nil)
	_, _ = pool.Add("disabled", "disabled-key", false)
	_, _ = pool.Add("enabled", "enabled-key", true)

	ctx, cancel := context.WithCancel(context.Background())
	startCatalogRefreshLoop(ctx, cfg, pool, 15*time.Millisecond)

	deadline := time.Now().Add(time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hits.Load() == 0 {
		cancel()
		t.Fatal("expected periodic catalog refresh to hit upstream")
	}
	cancel()
	got := getModelCatalog()
	if len(got) != 1 || got[0].ID != "deepseek/deepseek-v4-flash" {
		t.Fatalf("catalog after periodic refresh = %+v", got)
	}
}
