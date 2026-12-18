package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxWebToolRequestBytes  = 1 << 20        // 1 MiB
	maxWebToolResponseBytes = 16 * (1 << 20) // 16 MiB
)

type webSearchRequest struct {
	Query          string   `json:"query"`
	NumResults     *int     `json:"numResults,omitempty"`
	AllowedDomains []string `json:"allowedDomains,omitempty"`
	BlockedDomains []string `json:"blockedDomains,omitempty"`
}

type webFetchRequest struct {
	URL    string `json:"url"`
	Format string `json:"format,omitempty"`
}

// handleWebSearch bridges POST /v1/web-search to Command Code's /v1/web-search.
func handleWebSearch(cc *CCClient) http.HandlerFunc {
	return handleWebTool(cc, "/v1/web-search", func(raw []byte) ([]byte, string) {
		var req webSearchRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, "bad request body: " + err.Error()
		}
		if strings.TrimSpace(req.Query) == "" {
			return nil, "query is required"
		}
		if req.NumResults != nil && (*req.NumResults < 1 || *req.NumResults > 10) {
			return nil, "numResults must be between 1 and 10"
		}
		out, err := json.Marshal(req)
		if err != nil {
			return nil, "marshal request: " + err.Error()
		}
		return out, ""
	})
}

// handleWebFetch bridges POST /v1/web-fetch to Command Code's /v1/web-fetch.
func handleWebFetch(cc *CCClient) http.HandlerFunc {
	return handleWebTool(cc, "/v1/web-fetch", func(raw []byte) ([]byte, string) {
		var req webFetchRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, "bad request body: " + err.Error()
		}
		if strings.TrimSpace(req.URL) == "" {
			return nil, "url is required"
		}
		switch req.Format {
		case "", "markdown", "text", "html":
		default:
			return nil, "format must be one of markdown, text, html"
		}
		out, err := json.Marshal(req)
		if err != nil {
			return nil, "marshal request: " + err.Error()
		}
		return out, ""
	})
}

func handleWebTool(cc *CCClient, upstreamPath string, validate func([]byte) ([]byte, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeErrorWithCode(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxWebToolRequestBytes)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeErrorWithCode(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request body exceeds 1 MiB limit")
				return
			}
			writeErrorWithCode(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "bad request body: "+err.Error())
			return
		}

		payload, errMsg := validate(raw)
		if errMsg != "" {
			writeErrorWithCode(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", errMsg)
			return
		}

		ctx := r.Context()
		if zdr := strings.TrimSpace(r.Header.Get("X-Cmd-Zdr")); zdr != "" {
			ctx = withCmdZdr(ctx, zdr)
		}
		if moat := strings.TrimSpace(r.Header.Get("X-Cmd-Moat-Credits")); moat != "" {
			ctx = withCmdMoatCredits(ctx, moat)
		}
		if sid := strings.TrimSpace(r.Header.Get("X-Session-Id")); sid != "" {
			ctx = withSessionID(ctx, sid)
		}

		respBody, err := cc.sendWebTool(ctx, upstreamPath, payload)
		if err != nil {
			var upstreamErr *upstreamAPIError
			if errors.As(err, &upstreamErr) {
				if upstreamErr.RetryAfter != "" {
					w.Header().Set("Retry-After", upstreamErr.RetryAfter)
				}
				if upstreamErr.RequestID != "" {
					w.Header().Set("x-request-id", upstreamErr.RequestID)
				}
				writeErrorWithCode(w, upstreamErr.Status, upstreamErr.Type, upstreamErr.Code, upstreamErr.Message)
				return
			}
			writeErrorWithCode(w, http.StatusBadGateway, "server_error", "upstream_error", "upstream error: "+err.Error())
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
	}
}

func (c *CCClient) sendWebTool(ctx context.Context, path string, body []byte) ([]byte, error) {
	if c == nil {
		return nil, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "no_accounts",
			Message: "no enabled Command Code accounts",
		}
	}

	pool := c.pool()
	if pool.EnabledCount() == 0 {
		return nil, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "no_accounts",
			Message: "no enabled Command Code accounts",
		}
	}

	sessionID := deriveWebToolSessionID(ctx)
	if c.SessionIDDisabled() {
		sessionID = ""
	}
	var lastErr error
	for _, acct := range pool.AcquireOrder("") {
		respBody, err := c.doWebToolPost(ctx, path, body, acct.APIKey, c.effectiveZDR(ctx, acct), c.effectiveMoatCredits(ctx, acct), sessionID)
		if err == nil {
			acct.RecordSuccess()
			return respBody, nil
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !isUpgradeRequiredError(err) {
			acct.RecordFailure(err)
		}
		if !shouldFailover(err) {
			return nil, err
		}
		lastErr = err
		log.Printf("[WARN] account %s %s request failed, failing over: %v", acct.Name, path, err)
	}
	if lastErr != nil {
		return nil, lastErr
	}

	if paused := pool.PausedCount(); paused > 0 {
		message := fmt.Sprintf("%d Command Code account(s) paused below the remaining-credit threshold", paused)
		if wait := pool.EarliestRateLimitWait(time.Now()).Round(time.Second); wait > 0 {
			message += fmt.Sprintf("; next rate-limited account available in %s", wait)
		}
		return nil, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "quota_paused",
			Message: message,
		}
	}

	wait := pool.EarliestRateLimitWait(time.Now()).Round(time.Second)
	retryAfter := ""
	message := "all Command Code accounts are rate limited"
	if wait > 0 {
		retryAfter = strconv.FormatInt(int64(wait.Seconds()), 10)
		message += fmt.Sprintf("; next account available in %s", wait)
	}
	return nil, &upstreamAPIError{
		Status:     http.StatusTooManyRequests,
		Type:       "rate_limit_error",
		Code:       "rate_limit_exceeded",
		Message:    message,
		RetryAfter: retryAfter,
	}
}

func (c *CCClient) doWebToolPost(ctx context.Context, path string, body []byte, apiKey, zdr, moatCredits, sessionID string) ([]byte, error) {
	targetURL := strings.TrimRight(c.BaseURLValue(), "/") + path
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setCCGenerateHeaders(httpReq.Header, apiKey, sessionID)
	if zdr != "" {
		httpReq.Header.Set("X-Cmd-Zdr", zdr)
	}
	if moatCredits != "" {
		httpReq.Header.Set("X-Cmd-Moat-Credits", moatCredits)
	}

	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return nil, normalizeUpstreamError(resp.StatusCode, errBody, resp.Header)
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxWebToolResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	return respBody, nil
}

func deriveWebToolSessionID(ctx context.Context) string {
	if explicit := strings.TrimSpace(sessionIDFrom(ctx)); explicit != "" {
		if isUUID(explicit) {
			return strings.ToLower(explicit)
		}
		return deterministicUUID("header", explicit)
	}
	rnd, err := randomHex(16)
	if err != nil {
		return deterministicUUID("webtools", strconv.FormatInt(time.Now().UnixNano(), 10))
	}
	return deterministicUUID("webtools", rnd)
}
