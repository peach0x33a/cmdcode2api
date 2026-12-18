package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CCClient sends requests to the Command Code upstream, rotating across the
// accounts in its pool and failing over on account-scoped errors.
type CCClient struct {
	// APIKey is only used when Pool is nil (tests / legacy construction).
	APIKey  string
	Pool    *AccountPool
	Quota   *QuotaService
	BaseURL string
	Client  *http.Client

	// baseURLMu guards BaseURL, zdr, moatCredits, and disableSessionID, which
	// the admin API can update at runtime.
	baseURLMu        sync.RWMutex
	zdr              string
	moatCredits      string
	disableSessionID bool
}

func NewCCClient(apiKey, baseURL string) *CCClient {
	return NewCCClientWithPool(NewAccountPool([]AccountConfig{{Name: "default", APIKey: apiKey}}), baseURL)
}

func NewCCClientWithPool(pool *AccountPool, baseURL string) *CCClient {
	return &CCClient{
		Pool:    pool,
		BaseURL: baseURL,
		Client:  &http.Client{Timeout: 600 * time.Second},
	}
}

func (c *CCClient) BaseURLValue() string {
	c.baseURLMu.RLock()
	defer c.baseURLMu.RUnlock()
	return c.BaseURL
}

func (c *CCClient) SetBaseURL(url string) {
	c.baseURLMu.Lock()
	defer c.baseURLMu.Unlock()
	c.BaseURL = url
}

func (c *CCClient) ZDRMode() string {
	c.baseURLMu.RLock()
	defer c.baseURLMu.RUnlock()
	if mode, ok := normalizeGlobalZDRMode(c.zdr); ok {
		return mode
	}
	return ZDROff
}

func (c *CCClient) SetZDRMode(mode string) {
	norm, ok := normalizeGlobalZDRMode(mode)
	if !ok {
		norm = ZDROff
	}
	c.baseURLMu.Lock()
	defer c.baseURLMu.Unlock()
	c.zdr = norm
}

func (c *CCClient) MoatCreditsMode() string {
	c.baseURLMu.RLock()
	defer c.baseURLMu.RUnlock()
	if mode, ok := normalizeGlobalMoatCreditsMode(c.moatCredits); ok {
		return mode
	}
	return MoatCreditsPassthrough
}

func (c *CCClient) SetMoatCreditsMode(mode string) {
	norm, ok := normalizeGlobalMoatCreditsMode(mode)
	if !ok {
		norm = MoatCreditsPassthrough
	}
	c.baseURLMu.Lock()
	defer c.baseURLMu.Unlock()
	c.moatCredits = norm
}

// SessionIDDisabled reports whether the upstream session identity is
// suppressed for generation and web-tool requests.
func (c *CCClient) SessionIDDisabled() bool {
	c.baseURLMu.RLock()
	defer c.baseURLMu.RUnlock()
	return c.disableSessionID
}

func (c *CCClient) SetSessionIDDisabled(disabled bool) {
	c.baseURLMu.Lock()
	defer c.baseURLMu.Unlock()
	c.disableSessionID = disabled
}

const defaultCmdZdrValue = "1"

func (c *CCClient) effectiveZDR(ctx context.Context, acct *Account) string {
	if acct != nil {
		switch acct.ZDRMode() {
		case ZDROn:
			return defaultCmdZdrValue
		case ZDROff:
			return ""
		}
	}
	switch c.ZDRMode() {
	case ZDROn:
		return defaultCmdZdrValue
	case ZDRPassthrough:
		return normalizeClientZDRValue(cmdZdrFrom(ctx))
	default:
		return ""
	}
}

func normalizeClientZDRValue(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || v == "0" || strings.EqualFold(v, "false") {
		return ""
	}
	return defaultCmdZdrValue
}

const defaultCmdMoatCreditsValue = "1"

func (c *CCClient) effectiveMoatCredits(ctx context.Context, acct *Account) string {
	if acct != nil {
		switch acct.MoatCreditsMode() {
		case MoatCreditsOn:
			return defaultCmdMoatCreditsValue
		case MoatCreditsOff:
			return ""
		}
	}
	switch c.MoatCreditsMode() {
	case MoatCreditsOn:
		return defaultCmdMoatCreditsValue
	case MoatCreditsPassthrough:
		return normalizeClientMoatCreditsValue(cmdMoatCreditsFrom(ctx))
	default:
		return ""
	}
}

func normalizeClientMoatCreditsValue(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || v == "0" || strings.EqualFold(v, "false") {
		return ""
	}
	return defaultCmdMoatCreditsValue
}

func (c *CCClient) pool() *AccountPool {
	if c.Pool == nil {
		return NewAccountPool([]AccountConfig{{Name: "default", APIKey: c.APIKey}})
	}
	return c.Pool
}

type invalidRequestError struct {
	message string
}

func (e *invalidRequestError) Error() string {
	return e.message
}

type upstreamAPIError struct {
	Status     int
	Message    string
	Type       string
	Code       string
	MinVersion string
	RetryAfter string
	RequestID  string
}

func (e *upstreamAPIError) Error() string {
	if e.MinVersion != "" {
		return fmt.Sprintf("cc api error %d: %s (min_version=%s)", e.Status, e.Message, e.MinVersion)
	}
	return fmt.Sprintf("cc api error %d: %s", e.Status, e.Message)
}

func normalizeUpstreamError(status int, body []byte, header http.Header) *upstreamAPIError {
	type rateLimitInfo struct {
		Reset float64 `json:"reset"`
	}
	var payload struct {
		Message    string        `json:"message"`
		Type       string        `json:"type"`
		Code       string        `json:"code"`
		MinVersion string        `json:"minVersion"`
		RateLimit  rateLimitInfo `json:"rateLimit"`
		Error      struct {
			Message    string        `json:"message"`
			Type       string        `json:"type"`
			Code       string        `json:"code"`
			MinVersion string        `json:"minVersion"`
			RateLimit  rateLimitInfo `json:"rateLimit"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)

	message, code, minVersion := payload.Message, payload.Code, payload.MinVersion
	reset := payload.RateLimit.Reset
	if payload.Error.Message != "" {
		message = payload.Error.Message
	}
	if payload.Error.Code != "" {
		code = payload.Error.Code
	}
	if payload.Error.MinVersion != "" {
		minVersion = payload.Error.MinVersion
	}
	if payload.Error.RateLimit.Reset > 0 {
		reset = payload.Error.RateLimit.Reset
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" {
		message = http.StatusText(status)
	}

	typ, defaultCode := normalizedErrorTypeAndCode(status)
	if code == "" {
		code = defaultCode
	}
	minVersion = strings.TrimSpace(minVersion)

	if status == http.StatusUpgradeRequired || strings.EqualFold(code, "upgrade_required") {
		if minVersion != "" {
			log.Printf("[WARN] upstream requires command-code CLI upgrade (current=%s min_version=%s): %s", ccCLIVersion, minVersion, message)
		} else {
			log.Printf("[WARN] upstream requires command-code CLI upgrade (current=%s): %s", ccCLIVersion, message)
		}
	}

	retryAfter := header.Get("Retry-After")
	if (status == http.StatusTooManyRequests || strings.EqualFold(code, "RATE_LIMITED")) && retryAfter == "" {
		retryAfter = retryAfterFromRateLimit(reset, message, time.Now())
	}
	requestID := header.Get("x-request-id")
	if requestID == "" {
		requestID = header.Get("lb-request-id")
	}
	return &upstreamAPIError{
		Status:     status,
		Message:    message,
		Type:       typ,
		Code:       code,
		MinVersion: minVersion,
		RetryAfter: retryAfter,
		RequestID:  requestID,
	}
}

func normalizedErrorTypeAndCode(status int) (string, string) {
	switch status {
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		return "invalid_request_error", "invalid_request"
	case http.StatusUnauthorized:
		return "authentication_error", "invalid_api_key"
	case http.StatusForbidden:
		return "permission_error", "permission_denied"
	case http.StatusNotFound:
		return "not_found_error", "not_found"
	case http.StatusUpgradeRequired:
		return "api_error", "upgrade_required"
	case http.StatusTooManyRequests:
		return "rate_limit_error", "rate_limit_exceeded"
	default:
		if status >= http.StatusInternalServerError {
			return "server_error", "upstream_server_error"
		}
		return "api_error", "upstream_api_error"
	}
}

func retryAfterFromRateLimit(reset float64, message string, now time.Time) string {
	var resetAt time.Time
	if reset > 0 {
		seconds, fraction := math.Modf(reset)
		resetAt = time.Unix(int64(seconds), int64(fraction*float64(time.Second)))
	} else {
		lower := strings.ToLower(message)
		const marker = "resets at "
		if index := strings.Index(lower, marker); index >= 0 {
			fields := strings.Fields(message[index+len(marker):])
			if len(fields) > 0 {
				value := strings.Trim(fields[0], ".,;)]}")
				resetAt, _ = time.Parse(time.RFC3339Nano, value)
			}
		}
	}
	if resetAt.IsZero() || !resetAt.After(now) {
		return ""
	}
	seconds := int64((resetAt.Sub(now) + time.Second - 1) / time.Second)
	return strconv.FormatInt(seconds, 10)
}

// Send rotates across the account pool: each attempt uses the next eligible
// account, and account-scoped failures (401/403/429/5xx, transport errors)
// move on to the next one. Request-scoped failures (400/422, canceled
// contexts) return immediately. Failover only happens while the client
// response is still unwritten — once a stream starts, it is never replayed.
// The returned Account is the credential that produced the response or error.
func (c *CCClient) Send(ctx context.Context, req *ChatRequest) (*http.Response, *Account, error) {
	ccReq, err := openAIToCC(req)
	if err != nil {
		return nil, nil, err
	}

	sessionID := deriveSessionID(ctx, req, ccReq.Params.Model, ccReq.Params.System)
	upstreamSessionID := sessionID
	if c.SessionIDDisabled() {
		upstreamSessionID = ""
	}
	ccReq.ThreadID = upstreamSessionID

	body, err := json.Marshal(ccReq)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal cc request: %w", err)
	}

	log.Printf("%s model=%s reasoning_effort=%s",
		colorize("[CHAT]", ansiBlue),
		sanitizeLogField(ccReq.Params.Model),
		sanitizeLogField(reasoningEffortLogValue(req.ReasoningEffort, ccReq.Params.ReasoningEffort)),
	)

	pool := c.pool()
	attempts := pool.EnabledCount()
	if attempts == 0 {
		return nil, nil, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "no_accounts",
			Message: "no enabled Command Code accounts",
		}
	}

	candidates := pool.AcquireOrder(sessionID)
	modelInfo, hasModel := lookupModelInfo(ccReq.Params.Model)
	if len(candidates) > 0 && hasModel && modelInfo.ZDR != nil && !*modelInfo.ZDR {
		zdrAllowed := make([]*Account, 0, len(candidates))
		for _, acct := range candidates {
			if c.effectiveZDR(ctx, acct) != defaultCmdZdrValue {
				zdrAllowed = append(zdrAllowed, acct)
			}
		}
		if len(zdrAllowed) == 0 {
			return nil, nil, &invalidRequestError{message: fmt.Sprintf("model %q does not support zero data retention (ZDR)", ccReq.Params.Model)}
		}
		candidates = zdrAllowed
	}
	if c.Quota != nil && hasModel && len(candidates) > 0 {
		quotaAllowed := make([]*Account, 0, len(candidates))
		for _, acct := range candidates {
			if ModelAllowedForQuota(modelInfo, c.Quota.Get(acct.ID)) {
				quotaAllowed = append(quotaAllowed, acct)
			}
		}
		if len(quotaAllowed) > 0 {
			candidates = quotaAllowed
		}
	}

	var lastErr error
	var lastAcct *Account
	for _, acct := range candidates {
		lastAcct = acct
		resp, err := c.doSend(ctx, body, acct.APIKey, c.effectiveZDR(ctx, acct), c.effectiveMoatCredits(ctx, acct), upstreamSessionID)
		if err == nil {
			acct.RecordSuccess()
			return resp, acct, nil
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !isUpgradeRequiredError(err) {
			acct.RecordFailure(err)
		}
		if !shouldFailover(err) {
			return nil, acct, err
		}
		lastErr = err
		log.Printf("[WARN] account %s request failed, failing over: %v", acct.Name, err)
	}
	if lastErr != nil {
		return nil, lastAcct, lastErr
	}

	if paused := pool.PausedCount(); paused > 0 {
		message := fmt.Sprintf("%d Command Code account(s) paused below the remaining-credit threshold", paused)
		if waitSecs := ceilRateLimitSeconds(pool.EarliestRateLimitWait(time.Now())); waitSecs > 0 {
			message += fmt.Sprintf("; next rate-limited account available in %s", time.Duration(waitSecs)*time.Second)
		}
		return nil, nil, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "quota_paused",
			Message: message,
		}
	}

	waitSecs := ceilRateLimitSeconds(pool.EarliestRateLimitWait(time.Now()))
	retryAfter := ""
	message := "all Command Code accounts are rate limited"
	if waitSecs > 0 {
		retryAfter = strconv.FormatInt(waitSecs, 10)
		message += fmt.Sprintf("; next account available in %s", time.Duration(waitSecs)*time.Second)
	}
	return nil, nil, &upstreamAPIError{
		Status:     http.StatusTooManyRequests,
		Type:       "rate_limit_error",
		Code:       "rate_limit_exceeded",
		Message:    message,
		RetryAfter: retryAfter,
	}
}

func ceilRateLimitSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + time.Second - 1) / time.Second)
}

// isUpgradeRequiredError reports whether the upstream rejected the request
// because the reported CLI version is below its minimum supported version.
func isUpgradeRequiredError(err error) bool {
	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) {
		return false
	}
	return upstreamErr.Status == http.StatusUpgradeRequired || strings.EqualFold(upstreamErr.Code, "upgrade_required")
}

// shouldFailover reports whether an error is worth retrying with a different
// account. Anything that would fail identically on every account (a malformed
// request, an abandoned connection, or an upgrade_required CLI version error)
// is not.
func shouldFailover(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isUpgradeRequiredError(err) {
		return false
	}
	var invalid *invalidRequestError
	if errors.As(err, &invalid) {
		return false
	}
	var upstreamErr *upstreamAPIError
	if errors.As(err, &upstreamErr) {
		switch upstreamErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		case http.StatusBadRequest, http.StatusPaymentRequired:
			return isAccountCreditOrPlanError(upstreamErr)
		}
		return upstreamErr.Status >= http.StatusInternalServerError
	}
	return true
}

func isAccountCreditOrPlanError(err *upstreamAPIError) bool {
	if err == nil {
		return false
	}
	haystack := strings.ToLower(err.Code + " " + err.Message)
	for _, marker := range []string{
		"insufficient credits",
		"premium_credits_exhausted",
		"model_not_in_plan",
		"usage_exceeded",
	} {
		if strings.Contains(haystack, marker) {
			return true
		}
	}
	return false
}

// setCCHeaders applies the baseline CLI identity headers matching official
// command-code's buildCommandApiHeaders (used for quota, whoami, and models).
func setCCHeaders(h http.Header, apiKey string) {
	h.Set("Authorization", "Bearer "+apiKey)
	h.Set("User-Agent", ccUserAgent)
	h.Set("x-command-code-version", ccCLIVersion)
	h.Set("x-cli-environment", ccCLIEnvironment)
}

// setCCGenerateHeaders applies the full generation headers matching official
// command-code's buildCommandAuthHeaders, including the per-conversation
// x-session-id for sticky routing and prompt caching.
func setCCGenerateHeaders(h http.Header, apiKey, sessionID string) {
	setCCHeaders(h, apiKey)
	h.Set("x-project-slug", ccProjectSlug)
	h.Set("x-taste-learning", ccTasteLearning)
	if sessionID != "" {
		h.Set("x-session-id", sessionID)
	}
}

func (c *CCClient) doSend(ctx context.Context, body []byte, apiKey, zdr, moatCredits, sessionID string) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.BaseURLValue()+"/v1/generate", bytes.NewReader(body))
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

	resp, err := c.Client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		return nil, normalizeUpstreamError(resp.StatusCode, body, resp.Header)
	}
	return resp, nil
}

// maxSSELineBytes bounds one SSE line. A tool-call event carries the entire
// tool input inline, so this must clear the largest response the upstream can
// produce: maximumCCMaxTokens is roughly 800 KB of text, and JSON escaping
// inflates that further. Overshooting is reported as an error rather than
// silently truncating the stream.
const maxSSELineBytes = 32 * 1024 * 1024

// readSSELine reads one newline-terminated line of any length.
//
// bufio.Scanner cannot do this: a token larger than its buffer stops the scan
// with ErrTooLong, so a single oversized tool-call event would discard every
// event after it — including the finish event — and the client would see a
// stream that just stops.
func readSSELine(r *bufio.Reader) (string, error) {
	var line strings.Builder
	for {
		chunk, isPrefix, err := r.ReadLine()
		if line.Len()+len(chunk) > maxSSELineBytes {
			return "", fmt.Errorf("sse line exceeds %d bytes", maxSSELineBytes)
		}
		line.Write(chunk)
		if err != nil {
			return line.String(), err
		}
		if !isPrefix {
			return line.String(), nil
		}
	}
}

func decodeSSEEvent(payload string) (CCStreamEvent, error) {
	var ev CCStreamEvent
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&ev); err != nil {
		return ev, fmt.Errorf("parse sse data: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return ev, fmt.Errorf("parse sse data: trailing content: %w", err)
	}
	return ev, nil
}

// ccCLIVersion is reported as x-command-code-version on every upstream request.
// Keep it aligned with the command-code release the wire format below was
// verified against.
// Last verified against command-code 1.100.0 (/v1/generate, tool-call and
// reasoning events including MiMo V2.6 off effort, upgrade_required error
// handling, x-cmd-moat-credits, /v1/whoami and /v1/billing/* MOAT metadata,
// and /v1/usage/summary).
const ccCLIVersion = "1.100.0"

// ccCLIEnvironment mirrors the official CLI's x-cli-environment value.
const ccCLIEnvironment = "production"

// ccUserAgent matches the official CLI, which sends the literal "cli".
// The upstream keys its request handling off the CLI headers, so staying
// identical to the real client is safer than advertising ourselves.
const ccUserAgent = "cli"

// ccProjectSlug and ccTasteLearning match the auth headers sent by
// command-code's buildCommandAuthHeaders on /v1/generate.
const (
	ccProjectSlug   = "workspace"
	ccTasteLearning = "false"
)

// deriveSessionID returns a stable per-conversation UUID for x-session-id and
// body.threadId so multi-turn turns stick to the same cache/routing affinity
// without colliding across unrelated conversations.
//
// Precedence:
//  1. Explicit X-Session-Id request header (passed through if already a UUID,
//     otherwise hashed deterministically to a UUID).
//  2. OpenAI prompt_cache_key field.
//  3. Stable conversation prefix: (resolved model, system prompt, first user
//     message). Because the prefix stays constant across turns of the same
//     conversation, all turns share one UUID while distinct conversations get
//     distinct UUIDs.
func deriveSessionID(ctx context.Context, req *ChatRequest, resolvedModel, system string) string {
	if explicit := strings.TrimSpace(sessionIDFrom(ctx)); explicit != "" {
		if isUUID(explicit) {
			return strings.ToLower(explicit)
		}
		return deterministicUUID("header", explicit)
	}
	if key := strings.TrimSpace(req.PromptCacheKey); key != "" {
		if isUUID(key) {
			return strings.ToLower(key)
		}
		return deterministicUUID("cache_key", key)
	}
	return deterministicUUID("conv", resolvedModel, system, firstConversationSeed(req.Messages))
}

func firstConversationSeed(msgs []Message) string {
	var fallback string
	for _, m := range msgs {
		if m.Role == "system" || m.Role == "developer" {
			continue
		}
		seed := messageSeed(m)
		if m.Role == "user" {
			return seed
		}
		if fallback == "" {
			fallback = seed
		}
	}
	return fallback
}

func messageSeed(m Message) string {
	if text, ok := m.Content.TextValue(); ok {
		return text
	}
	var b strings.Builder
	for _, p := range m.Content.PartsValue() {
		switch p.Type {
		case "text":
			b.WriteString("t:")
			b.WriteString(p.Text)
			b.WriteByte('\n')
		case "image_url":
			b.WriteString("img:")
			if p.ImageURL != nil {
				b.WriteString(p.ImageURL.URL)
			}
			b.WriteByte('\n')
		default:
			b.WriteString(p.Type)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// ccPlatform returns the Node.js process.platform string (darwin, linux, win32)
// that command-code reports in config.environment.
func ccPlatform() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

type streamEndKind uint8

const (
	streamEndEOF streamEndKind = iota + 1
	streamEndDone
)

// ParseStreamEvents reads upstream SSE events. Callers that need to distinguish
// an explicit [DONE] from a bare EOF use parseStreamEvents directly.
func ParseStreamEvents(resp *http.Response, onEvent func(CCStreamEvent) error) error {
	_, err := parseStreamEvents(resp, onEvent)
	return err
}

func parseStreamEvents(resp *http.Response, onEvent func(CCStreamEvent) error) (streamEndKind, error) {
	defer resp.Body.Close()
	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	var dataLines []string
	dataBytes := 0

	dispatch := func() (bool, error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = nil
		dataBytes = 0
		if strings.TrimSpace(payload) == "" {
			return false, nil
		}
		if strings.TrimSpace(payload) == "[DONE]" {
			return true, nil
		}
		ev, err := decodeSSEEvent(payload)
		if err != nil {
			return false, err
		}
		if err := onEvent(ev); err != nil {
			return false, err
		}
		return false, nil
	}

	for {
		raw, readErr := readSSELine(reader)
		line := strings.TrimSuffix(raw, "\r")

		switch {
		case line == "":
			done, err := dispatch()
			if err != nil {
				return 0, err
			}
			if done {
				return streamEndDone, nil
			}
		case strings.HasPrefix(line, ":"):
			// SSE comment/keep-alive.
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(line, "data:")
			if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
			dataBytes += len(value)
			if dataBytes > maxSSELineBytes {
				return 0, fmt.Errorf("sse event exceeds %d bytes", maxSSELineBytes)
			}
			dataLines = append(dataLines, value)
		case isSSEFieldLine(line):
			// event, id and retry fields do not carry the JSON payload.
		default:
			// Preserve compatibility with upstreams that send bare JSON lines.
			if len(dataLines) > 0 {
				done, err := dispatch()
				if err != nil {
					return 0, err
				}
				if done {
					return streamEndDone, nil
				}
			}
			dataLines = append(dataLines, strings.TrimSpace(line))
			done, err := dispatch()
			if err != nil {
				return 0, err
			}
			if done {
				return streamEndDone, nil
			}
		}

		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return 0, readErr
			}
			done, err := dispatch()
			if err != nil {
				return 0, err
			}
			if done {
				return streamEndDone, nil
			}
			return streamEndEOF, nil
		}
	}
}

// isSSEFieldLine reports whether a line begins with a known non-data SSE field.
func isSSEFieldLine(line string) bool {
	for _, field := range []string{"event:", "id:", "retry:"} {
		if strings.HasPrefix(line, field) {
			return true
		}
	}
	return false
}

// ====================== 格式转换 ======================

// resolveModelName 将客户端传来的 model ID 映射为 CC API 期望的格式。
// 优先使用动态 modelCatalog（来自 /provider/v1/models），
// 回退到根据模型名推断 provider 前缀。
func resolveModelName(model string) string {
	return resolveCanonicalModelID(model)
}

const (
	defaultCCMaxTokens = 64_000
	maximumCCMaxTokens = 200_000
)

// normalizeReasoningEffort maps OpenAI-style thinking levels onto the values
// Command Code accepts in params.reasoning_effort. "none" and "minimal" are
// client spellings of the lowest levels; an empty value is omitted so the
// upstream model/provider default remains in effect.
func normalizeReasoningEffort(value string) (string, error) {
	effort := strings.ToLower(strings.TrimSpace(value))
	switch effort {
	case "":
		return "", nil
	case "none":
		return "off", nil
	case "minimal":
		return "low", nil
	case "off", "low", "medium", "high", "xhigh", "max":
		return effort, nil
	default:
		return "", &invalidRequestError{message: fmt.Sprintf(
			"unsupported reasoning_effort %q (use one of: off, low, medium, high, xhigh, max)",
			value,
		)}
	}
}

func validateTemperature(temp *float64) error {
	if temp == nil {
		return nil
	}
	v := *temp
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 2 {
		return &invalidRequestError{message: fmt.Sprintf("temperature must be between 0 and 2, got %v", v)}
	}
	return nil
}

// applyToolChoice adapts OpenAI tool_choice to Command Code's wire tools list.
// Command Code /v1/generate does not expose a native tool_choice field, so
// "none" clears tools, a named function narrows tools to that declaration, and
// "auto"/"required" keep the full list.
func applyToolChoice(tools []CCTool, raw json.RawMessage) ([]CCTool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return tools, nil
	}

	var mode string
	if err := json.Unmarshal(trimmed, &mode); err == nil {
		switch strings.ToLower(strings.TrimSpace(mode)) {
		case "auto", "required":
			return tools, nil
		case "none":
			return []CCTool{}, nil
		default:
			return nil, &invalidRequestError{message: fmt.Sprintf("unsupported tool_choice %q (use one of: auto, none, required, or a function object)", mode)}
		}
	}

	var obj struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, &invalidRequestError{message: "tool_choice must be a string or object"}
	}
	if obj.Type != "function" {
		return nil, &invalidRequestError{message: fmt.Sprintf("unsupported tool_choice type %q", obj.Type)}
	}
	target := strings.TrimSpace(obj.Name)
	if obj.Function != nil && strings.TrimSpace(obj.Function.Name) != "" {
		target = strings.TrimSpace(obj.Function.Name)
	}
	if target == "" {
		return nil, &invalidRequestError{message: "tool_choice function requires a non-empty name"}
	}
	for _, t := range tools {
		if t.Name == target {
			return []CCTool{t}, nil
		}
	}
	return nil, &invalidRequestError{message: fmt.Sprintf("tool_choice references unknown tool %q", target)}
}

func openAIToCC(req *ChatRequest) (CCRequest, error) {
	tools, err := applyToolChoice(toolsToCC(req.Tools), req.ToolChoice)
	if err != nil {
		return CCRequest{}, err
	}
	msgs, err := messagesToCC(req.Messages)
	if err != nil {
		return CCRequest{}, err
	}
	system := extractSystem(req.Messages)
	if err := validateTemperature(req.Temperature); err != nil {
		return CCRequest{}, err
	}
	if req.N != nil && *req.N != 1 {
		return CCRequest{}, &invalidRequestError{message: fmt.Sprintf("unsupported n=%d (only n=1 is supported)", *req.N)}
	}
	effort, err := normalizeReasoningEffort(req.ReasoningEffort)
	if err != nil {
		return CCRequest{}, err
	}
	resolvedModel := resolveModelName(req.Model)
	modelInfo, hasModel := lookupModelInfo(resolvedModel)
	if hasModel && len(modelInfo.ReasoningEfforts) > 0 && effort != "" {
		supported := false
		for _, allowed := range modelInfo.ReasoningEfforts {
			if strings.EqualFold(strings.TrimSpace(allowed), effort) {
				supported = true
				break
			}
		}
		if !supported {
			return CCRequest{}, &invalidRequestError{message: fmt.Sprintf(
				"reasoning_effort %q is not supported by model %q (supported: %s)",
				effort, resolvedModel, strings.Join(modelInfo.ReasoningEfforts, ", "),
			)}
		}
	}

	cc := CCRequest{
		Config: CCConfig{
			WorkingDir:    "/",
			Date:          time.Now().Format("2006-01-02"),
			Environment:   ccPlatform(),
			Structure:     []string{},
			RecentCommits: []any{},
		},
		Memory:         nil,
		Taste:          nil,
		Skills:         nil,
		PermissionMode: "standard",
		Params: CCParams{
			Model:           resolvedModel,
			Messages:        msgs,
			Tools:           tools,
			System:          system,
			MaxTokens:       req.OutputTokenBudget(),
			Stream:          true, // CC API 只支持流式
			Temperature:     req.Temperature,
			ReasoningEffort: effort,
		},
	}
	// command-code's main agent, print mode, and subagents all request 64k
	// output tokens. Match that behavior when OpenAI-compatible clients omit
	// max_tokens so long tool arguments are not cut off at the old 4k default.
	if cc.Params.MaxTokens <= 0 {
		cc.Params.MaxTokens = defaultCCMaxTokens
	}
	if hasModel && modelInfo.MaxOutputTokens > 0 {
		if cc.Params.MaxTokens > modelInfo.MaxOutputTokens {
			cc.Params.MaxTokens = modelInfo.MaxOutputTokens
		}
	} else if cc.Params.MaxTokens > maximumCCMaxTokens {
		cc.Params.MaxTokens = maximumCCMaxTokens
	}
	return cc, nil
}

func extractSystem(msgs []Message) string {
	var parts []string
	for _, m := range msgs {
		if m.Role == "system" || m.Role == "developer" {
			if text := m.Content.PlainText(); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func messagesToCC(msgs []Message) ([]CCMsg, error) {
	var out []CCMsg
	var pendingToolImages []CCPart
	flushToolImages := func() {
		if len(pendingToolImages) > 0 {
			out = append(out, CCMsg{Role: "user", Content: pendingToolImages})
			pendingToolImages = nil
		}
	}
	toolNames := make(map[string]string)
	for _, m := range msgs {
		if m.Role == "system" || m.Role == "developer" {
			continue // 已提取到 top-level system
		}
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					toolNames[tc.ID] = tc.Function.Name
				}
			}
		}
		if m.Role == "tool" {
			if m.Name == "" {
				m.Name = toolNames[m.ToolCallID]
			}
			content, hoisted, err := toolContentToCC(m, len(pendingToolImages))
			if err != nil {
				return nil, err
			}
			out = append(out, CCMsg{Role: "tool", Content: content})
			pendingToolImages = append(pendingToolImages, hoisted...)
			continue
		}
		flushToolImages()
		content, err := contentToCC(m)
		if err != nil {
			return nil, err
		}
		out = append(out, CCMsg{Role: roleToCC(m.Role), Content: content})
	}
	flushToolImages()
	return out, nil
}

func roleToCC(role string) string {
	switch role {
	case "assistant", "tool":
		return role
	default:
		return "user"
	}
}

func imagePartToCC(part ContentPart) (CCPart, error) {
	if part.ImageURL == nil || part.ImageURL.URL == "" {
		return CCPart{}, &invalidRequestError{message: "image_url content requires a non-empty url"}
	}
	mediaType, data, err := parseDataURL(part.ImageURL.URL)
	if err != nil {
		return CCPart{}, &invalidRequestError{message: err.Error()}
	}
	return CCPart{
		Type:     "image",
		Image:    "data:" + mediaType + ";base64," + data,
		MimeType: mediaType,
	}, nil
}

func toolContentToCC(m Message, imageOffset int) ([]CCPart, []CCPart, error) {
	if m.ToolCallID == "" {
		return nil, nil, &invalidRequestError{message: "tool message requires tool_call_id"}
	}
	if m.Name == "" {
		return nil, nil, &invalidRequestError{message: fmt.Sprintf("cannot resolve tool name for tool_call_id %q", m.ToolCallID)}
	}
	parts := m.Content.PartsValue()
	var hoistedImages []CCPart
	var textBuf strings.Builder
	wrotePlaceholder := false
	for _, part := range parts {
		switch part.Type {
		case "text":
			if wrotePlaceholder && part.Text != "" && !strings.HasPrefix(part.Text, "\n") {
				textBuf.WriteByte('\n')
			}
			textBuf.WriteString(part.Text)
			wrotePlaceholder = false
		case "image_url":
			imgPart, err := imagePartToCC(part)
			if err != nil {
				return nil, nil, err
			}
			hoistedImages = append(hoistedImages, imgPart)
			if textBuf.Len() > 0 && !strings.HasSuffix(textBuf.String(), "\n") {
				textBuf.WriteByte('\n')
			}
			fmt.Fprintf(&textBuf, "[image %d attached below]", imageOffset+len(hoistedImages))
			wrotePlaceholder = true
		default:
			return nil, nil, &invalidRequestError{message: fmt.Sprintf("unsupported tool result content type %q", part.Type)}
		}
	}
	outputValue := m.Content.PlainText()
	if len(hoistedImages) > 0 {
		outputValue = textBuf.String()
	}
	return []CCPart{{
		Type:       "tool-result",
		ToolCallID: m.ToolCallID,
		ToolName:   m.Name,
		Output: &CCOutput{
			Type:  "text",
			Value: outputValue,
		},
	}}, hoistedImages, nil
}

func contentToCC(m Message) ([]CCPart, error) {
	if m.Role == "tool" {
		parts, _, err := toolContentToCC(m, 0)
		return parts, err
	}

	parts := []CCPart{}
	if m.Role == "assistant" && m.ReasoningContent != "" {
		parts = append(parts, CCPart{Type: "reasoning", Text: m.ReasoningContent})
	}
	if text, ok := m.Content.TextValue(); ok && text != "" {
		parts = append(parts, CCPart{Type: "text", Text: text})
	}
	for _, part := range m.Content.PartsValue() {
		switch part.Type {
		case "text":
			if part.Text != "" {
				parts = append(parts, CCPart{Type: "text", Text: part.Text})
			}
		case "image_url":
			imgPart, err := imagePartToCC(part)
			if err != nil {
				return nil, err
			}
			parts = append(parts, imgPart)
		default:
			return nil, &invalidRequestError{message: fmt.Sprintf("unsupported message content type %q", part.Type)}
		}
	}

	for _, tc := range m.ToolCalls {
		if tc.ID == "" {
			return nil, &invalidRequestError{message: "assistant tool call requires a non-empty id"}
		}
		if tc.Function.Name == "" {
			return nil, &invalidRequestError{message: fmt.Sprintf("assistant tool call %q requires a non-empty function name", tc.ID)}
		}
		input, err := validateToolInputObject(tc.Function.Arguments)
		if err != nil {
			return nil, &invalidRequestError{message: fmt.Sprintf("assistant tool call %q has invalid arguments: %v", tc.ID, err)}
		}
		parts = append(parts, CCPart{
			Type:       "tool-call",
			ToolCallID: tc.ID,
			ToolName:   tc.Function.Name,
			Input:      input,
		})
	}

	return parts, nil
}

func validateToolInputObject(arguments string) (json.RawMessage, error) {
	arguments = strings.TrimSpace(arguments)
	if arguments == "" {
		arguments = "{}"
	}
	decoder := json.NewDecoder(strings.NewReader(arguments))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, fmt.Errorf("arguments must be a JSON object")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return nil, fmt.Errorf("trailing content: %w", err)
	}
	return json.RawMessage(arguments), nil
}

func toolsToCC(tools []Tool) []CCTool {
	if tools == nil {
		return []CCTool{}
	}
	out := make([]CCTool, 0, len(tools))
	for _, t := range tools {
		schema := t.Function.Parameters
		if len(schema) == 0 {
			// OpenAI lets a no-argument tool omit parameters, but the upstream
			// expects every tool to carry a schema. Send the canonical empty
			// object so one no-arg tool does not invalidate the whole request.
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, CCTool{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			InputSchema: schema,
		})
	}
	return out
}

// parseDataURL parses a base64 image data URL. Remote image URLs are rejected
// because the Command Code payload requires inline image data.
func parseDataURL(rawURL string) (string, string, error) {
	if !strings.HasPrefix(rawURL, "data:") {
		return "", "", fmt.Errorf("image_url must be a base64 data URL")
	}
	after := strings.TrimPrefix(rawURL, "data:")
	parts := strings.SplitN(after, ",", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("image_url contains an invalid data URL")
	}
	if !strings.HasSuffix(parts[0], ";base64") {
		return "", "", fmt.Errorf("image_url data URL must use base64 encoding")
	}
	mediaType := strings.TrimSuffix(parts[0], ";base64")
	if !strings.HasPrefix(mediaType, "image/") {
		return "", "", fmt.Errorf("image_url data URL must contain an image media type")
	}
	if _, err := base64.StdEncoding.DecodeString(parts[1]); err != nil {
		if _, rawErr := base64.RawStdEncoding.DecodeString(parts[1]); rawErr != nil {
			return "", "", fmt.Errorf("image_url contains invalid base64 data: %w", err)
		}
	}
	return mediaType, parts[1], nil
}
