package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHandleWebSearchValidation(t *testing.T) {
	cc := NewCCClient("cc-key", "http://127.0.0.1:0")
	handler := handleWebSearch(cc)

	t.Run("method not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/web-search", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		if rec.Header().Get("Allow") != http.MethodPost {
			t.Fatalf("Allow = %q, want POST", rec.Header().Get("Allow"))
		}
	})

	t.Run("body exceeds 1 MiB", func(t *testing.T) {
		oversized := `{"query":"` + strings.Repeat("a", 1<<20) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/v1/web-search", strings.NewReader(oversized))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
	})

	cases := []struct {
		name string
		body string
	}{
		{"invalid json", `{bad`},
		{"missing query", `{}`},
		{"blank query", `{"query":"   "}`},
		{"numResults zero", `{"query":"golang","numResults":0}`},
		{"numResults eleven", `{"query":"golang","numResults":11}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/web-search", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("invalid error JSON: %v", err)
			}
			errObj, _ := payload["error"].(map[string]any)
			if errObj["type"] != "invalid_request_error" {
				t.Fatalf("error.type = %v, want invalid_request_error", errObj["type"])
			}
		})
	}
}

func TestHandleWebFetchValidation(t *testing.T) {
	cc := NewCCClient("cc-key", "http://127.0.0.1:0")
	handler := handleWebFetch(cc)

	t.Run("method not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/v1/web-fetch", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
	})

	t.Run("body exceeds 1 MiB", func(t *testing.T) {
		oversized := `{"url":"https://example.com/` + strings.Repeat("a", 1<<20) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/v1/web-fetch", strings.NewReader(oversized))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
	})

	cases := []struct {
		name string
		body string
	}{
		{"invalid json", `{`},
		{"missing url", `{}`},
		{"blank url", `{"url":" \t "}`},
		{"invalid format", `{"url":"https://example.com","format":"pdf"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/web-fetch", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestHandleWebSearchForwardingAndVerbatimResponse(t *testing.T) {
	var gotPath string
	var gotHeaders http.Header
	var gotBody webSearchRequest
	const upstreamJSON = `{"results":[{"title":"Go","url":"https://go.dev","snippet":"The Go Programming Language"}],"raw_extra":true}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode upstream body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(upstreamJSON))
	}))
	defer upstream.Close()

	cc := NewCCClient("cc-search-key", upstream.URL)
	cc.SetZDRMode(ZDRPassthrough)
	handler := handleWebSearch(cc)

	req := httptest.NewRequest(http.MethodPost, "/v1/web-search", strings.NewReader(`{
		"query": "golang web search",
		"numResults": 5,
		"allowedDomains": ["go.dev"],
		"blockedDomains": ["spam.example"]
	}`))
	req.Header.Set("X-Cmd-Zdr", "zdr-token-abc")
	req.Header.Set("X-Session-Id", "11111111-2222-3333-4444-555555555555")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != upstreamJSON {
		t.Fatalf("body = %q, want verbatim %q", rec.Body.String(), upstreamJSON)
	}
	if gotPath != "/v1/web-search" {
		t.Fatalf("upstream path = %q, want /v1/web-search", gotPath)
	}
	if gotHeaders.Get("Authorization") != "Bearer cc-search-key" {
		t.Fatalf("Authorization = %q", gotHeaders.Get("Authorization"))
	}
	if gotHeaders.Get("Content-Type") != "application/json" {
		t.Fatalf("Content-Type = %q", gotHeaders.Get("Content-Type"))
	}
	if gotHeaders.Get("x-command-code-version") != ccCLIVersion {
		t.Fatalf("x-command-code-version = %q, want %q", gotHeaders.Get("x-command-code-version"), ccCLIVersion)
	}
	if gotHeaders.Get("x-project-slug") != ccProjectSlug {
		t.Fatalf("x-project-slug = %q, want %q", gotHeaders.Get("x-project-slug"), ccProjectSlug)
	}
	if gotHeaders.Get("x-session-id") != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("x-session-id = %q", gotHeaders.Get("x-session-id"))
	}
	if gotHeaders.Get("X-Cmd-Zdr") != "1" {
		t.Fatalf("X-Cmd-Zdr = %q, want 1", gotHeaders.Get("X-Cmd-Zdr"))
	}
	if gotBody.Query != "golang web search" || gotBody.NumResults == nil || *gotBody.NumResults != 5 {
		t.Fatalf("forwarded body = %+v", gotBody)
	}
	if len(gotBody.AllowedDomains) != 1 || gotBody.AllowedDomains[0] != "go.dev" {
		t.Fatalf("allowedDomains = %v", gotBody.AllowedDomains)
	}
	if len(gotBody.BlockedDomains) != 1 || gotBody.BlockedDomains[0] != "spam.example" {
		t.Fatalf("blockedDomains = %v", gotBody.BlockedDomains)
	}
}

func TestHandleWebFetchFormatsAndFreshSessionID(t *testing.T) {
	for _, format := range []string{"", "markdown", "text", "html"} {
		t.Run("format_"+format, func(t *testing.T) {
			var gotPath, gotSession, gotZDR string
			var gotReq webFetchRequest
			upstreamResp := `{"url":"https://example.com","content":"ok"}`

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotSession = r.Header.Get("x-session-id")
				gotZDR = r.Header.Get("X-Cmd-Zdr")
				_ = json.NewDecoder(r.Body).Decode(&gotReq)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(upstreamResp))
			}))
			defer upstream.Close()

			cc := NewCCClient("cc-fetch-key", upstream.URL)
			cc.SetZDRMode(ZDROn)
			handler := handleWebFetch(cc)

			body := `{"url":"https://example.com"}`
			if format != "" {
				body = `{"url":"https://example.com","format":"` + format + `"}`
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/web-fetch", strings.NewReader(body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if rec.Body.String() != upstreamResp {
				t.Fatalf("body = %q, want %q", rec.Body.String(), upstreamResp)
			}
			if gotPath != "/v1/web-fetch" {
				t.Fatalf("path = %q, want /v1/web-fetch", gotPath)
			}
			if !isUUID(gotSession) {
				t.Fatalf("x-session-id = %q, want valid UUID", gotSession)
			}
			if gotZDR != defaultCmdZdrValue {
				t.Fatalf("X-Cmd-Zdr = %q, want %q", gotZDR, defaultCmdZdrValue)
			}
			if gotReq.URL != "https://example.com" || gotReq.Format != format {
				t.Fatalf("forwarded = %+v", gotReq)
			}
		})
	}
}

func TestHandleWebFetchOmitsSessionIDWhenDisabled(t *testing.T) {
	var gotSession string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("x-session-id")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"url":"https://example.com","content":"ok"}`))
	}))
	defer upstream.Close()

	cc := NewCCClient("cc-fetch-key", upstream.URL)
	cc.SetSessionIDDisabled(true)
	handler := handleWebFetch(cc)

	req := httptest.NewRequest(http.MethodPost, "/v1/web-fetch", strings.NewReader(`{"url":"https://example.com"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if gotSession != "" {
		t.Fatalf("x-session-id = %q, want omitted", gotSession)
	}
}

func TestHandleWebToolsPoolFailoverAndErrorNormalization(t *testing.T) {
	t.Run("failover from rate-limited first account to second", func(t *testing.T) {
		var attempts atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			if r.Header.Get("Authorization") == "Bearer key-1" {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"too many requests","code":"rate_limited"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer upstream.Close()

		pool := NewAccountPool([]AccountConfig{
			{Name: "a1", APIKey: "key-1"},
			{Name: "a2", APIKey: "key-2"},
		})
		cc := NewCCClientWithPool(pool, upstream.URL)
		req := httptest.NewRequest(http.MethodPost, "/v1/web-search", strings.NewReader(`{"query":"failover"}`))
		rec := httptest.NewRecorder()
		handleWebSearch(cc).ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("non-failover 400 returns normalized OpenAI error without retrying", func(t *testing.T) {
		var attempts atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("x-request-id", "req-web-400")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad domain filter","code":"invalid_domain"}}`))
		}))
		defer upstream.Close()

		pool := NewAccountPool([]AccountConfig{
			{Name: "a1", APIKey: "key-1"},
			{Name: "a2", APIKey: "key-2"},
		})
		cc := NewCCClientWithPool(pool, upstream.URL)
		req := httptest.NewRequest(http.MethodPost, "/v1/web-fetch", strings.NewReader(`{"url":"https://example.com"}`))
		rec := httptest.NewRecorder()
		handleWebFetch(cc).ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1 (400 should not failover)", attempts.Load())
		}
		if rec.Header().Get("x-request-id") != "req-web-400" {
			t.Fatalf("x-request-id = %q, want req-web-400", rec.Header().Get("x-request-id"))
		}
		var errPayload struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errPayload); err != nil {
			t.Fatalf("decode error JSON: %v", err)
		}
		if errPayload.Error.Type != "invalid_request_error" || errPayload.Error.Code != "invalid_domain" || errPayload.Error.Message != "bad domain filter" {
			t.Fatalf("unexpected error payload: %+v", errPayload.Error)
		}
	})

	t.Run("all accounts fail 502 returns normalized error JSON", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`upstream down`))
		}))
		defer upstream.Close()

		cc := NewCCClient("key-only", upstream.URL)
		req := httptest.NewRequest(http.MethodPost, "/v1/web-search", strings.NewReader(`{"query":"test"}`))
		rec := httptest.NewRecorder()
		handleWebSearch(cc).ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}
		var errPayload struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errPayload); err != nil {
			t.Fatalf("decode error JSON: %v", err)
		}
		if errPayload.Error.Type != "server_error" || errPayload.Error.Code != "upstream_server_error" || errPayload.Error.Message != "upstream down" {
			t.Fatalf("unexpected error payload: %+v", errPayload.Error)
		}
	})

	t.Run("no enabled accounts returns 503", func(t *testing.T) {
		cc := NewCCClientWithPool(NewAccountPool(nil), "http://127.0.0.1:0")
		req := httptest.NewRequest(http.MethodPost, "/v1/web-fetch", strings.NewReader(`{"url":"https://example.com"}`))
		rec := httptest.NewRecorder()
		handleWebFetch(cc).ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})
}

func TestWebSearchPassthroughMoatCreditsHeader(t *testing.T) {
	var gotMoat string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMoat = r.Header.Get("X-Cmd-Moat-Credits")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer upstream.Close()

	cc := NewCCClient("test-key", upstream.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/web-search", strings.NewReader(`{"query":"moat"}`))
	req.Header.Set("X-Cmd-Moat-Credits", "1")
	rec := httptest.NewRecorder()
	handleWebSearch(cc).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if gotMoat != "1" {
		t.Fatalf("upstream X-Cmd-Moat-Credits = %q, want 1", gotMoat)
	}
}
