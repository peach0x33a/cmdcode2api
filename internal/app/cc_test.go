package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenAIToCCExtractsSystemAndContent(t *testing.T) {
	req := &ChatRequest{
		Model: "deepseek/deepseek-v4-flash",
		Messages: []Message{
			{Role: "system", Content: TextContent("be terse")},
			{Role: "user", Content: TextContent("hello")},
		},
	}

	got, err := openAIToCC(req)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if got.Params.Model != req.Model {
		t.Fatalf("model = %q, want %q", got.Params.Model, req.Model)
	}
	if got.Params.System != "be terse" {
		t.Fatalf("system = %q", got.Params.System)
	}
	if len(got.Params.Messages) != 1 {
		t.Fatalf("messages len = %d", len(got.Params.Messages))
	}
	if got.Params.Messages[0].Content[0].Text != "hello" {
		t.Fatalf("text = %q", got.Params.Messages[0].Content[0].Text)
	}
}

func TestOpenAIToCCUsesCommandCodeDefaultMaxTokens(t *testing.T) {
	req := &ChatRequest{
		Model:    "deepseek/deepseek-v4-pro",
		Messages: []Message{{Role: "user", Content: TextContent("hello")}},
	}

	got, err := openAIToCC(req)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if got.Params.MaxTokens != defaultCCMaxTokens {
		t.Fatalf("max_tokens = %d, want command-code default %d", got.Params.MaxTokens, defaultCCMaxTokens)
	}

	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"max_tokens":64000`) {
		t.Fatalf("default max_tokens missing from CC request: %s", encoded)
	}
}

func TestOpenAIToCCPreservesAndCapsExplicitMaxTokens(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input int
		want  int
	}{
		{name: "preserved", input: 32768, want: 32768},
		{name: "capped", input: 300000, want: maximumCCMaxTokens},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := openAIToCC(&ChatRequest{
				Model:     "deepseek/deepseek-v4-pro",
				Messages:  []Message{{Role: "user", Content: TextContent("hello")}},
				MaxTokens: tt.input,
			})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if got.Params.MaxTokens != tt.want {
				t.Fatalf("max_tokens = %d, want %d", got.Params.MaxTokens, tt.want)
			}
		})
	}
}

func TestOpenAIToCCForwardsReasoningEffort(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "off", input: "off", want: "off"},
		{name: "low", input: "low", want: "low"},
		{name: "medium", input: "medium", want: "medium"},
		{name: "high", input: "high", want: "high"},
		{name: "xhigh", input: "xhigh", want: "xhigh"},
		{name: "max", input: "max", want: "max"},
		{name: "none alias", input: "none", want: "off"},
		{name: "minimal alias", input: "minimal", want: "low"},
		{name: "case and space", input: " High ", want: "high"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := openAIToCC(&ChatRequest{
				Model:           "deepseek/deepseek-v4.1-flash",
				Messages:        []Message{{Role: "user", Content: TextContent("hello")}},
				ReasoningEffort: tt.input,
			})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if got.Params.ReasoningEffort != tt.want {
				t.Fatalf("reasoning_effort = %q, want %q", got.Params.ReasoningEffort, tt.want)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(encoded), `"reasoning_effort":"`+tt.want+`"`) {
				t.Fatalf("reasoning_effort missing from CC request: %s", encoded)
			}
		})
	}
}

func TestOpenAIToCCOmitsEmptyReasoningEffort(t *testing.T) {
	got, err := openAIToCC(&ChatRequest{
		Model:    "deepseek/deepseek-v4.1-flash",
		Messages: []Message{{Role: "user", Content: TextContent("hello")}},
	})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(encoded), `"reasoning_effort"`) {
		t.Fatalf("empty reasoning_effort must be omitted: %s", encoded)
	}
}

func TestOpenAIToCCRejectsUnknownReasoningEffort(t *testing.T) {
	_, err := openAIToCC(&ChatRequest{
		Model:           "deepseek/deepseek-v4.1-flash",
		Messages:        []Message{{Role: "user", Content: TextContent("hello")}},
		ReasoningEffort: "ultra",
	})
	var invalid *invalidRequestError
	if !errors.As(err, &invalid) {
		t.Fatalf("error = %v, want invalidRequestError", err)
	}
}

func TestCCClientSendForwardsReasoningEffortOnWire(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "high", input: "high", want: "high"},
		{name: "none alias", input: "none", want: "off"},
		{name: "minimal alias", input: "minimal", want: "low"},
		{name: "case and space", input: " High ", want: "high"},
		{name: "omitted", input: "", want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var raw []byte
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ = io.ReadAll(r.Body)
				_, _ = io.WriteString(w, `{}`)
			}))
			defer upstream.Close()

			client := NewCCClient("test-key", upstream.URL)
			resp, _, err := client.Send(context.Background(), &ChatRequest{
				Model:           "deepseek/deepseek-v4.1-flash",
				Messages:        []Message{{Role: "user", Content: TextContent("hello")}},
				ReasoningEffort: tt.input,
			})
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			resp.Body.Close()

			var payload struct {
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("decode cc request: %v (body=%s)", err, raw)
			}
			got, present := payload.Params["reasoning_effort"]
			if tt.want == "" {
				if present {
					t.Fatalf("reasoning_effort = %v, want omitted; body=%s", got, raw)
				}
				return
			}
			if !present || got != tt.want {
				t.Fatalf("reasoning_effort = %v (present=%t), want %q; body=%s", got, present, tt.want, raw)
			}
		})
	}
}

func TestMessagesToCCUsesStructuredToolHistory(t *testing.T) {
	got, err := messagesToCC([]Message{
		{
			Role:             "assistant",
			Content:          TextContent("checking"),
			ReasoningContent: "need lookup",
			ToolCalls: []ToolCall{{
				ID: "call-1", Type: "function",
				Function: CallFunc{Name: "lookup", Arguments: `{"query":"kimi"}`},
			}},
		},
		{
			Role:       "tool",
			ToolCallID: "call-1",
			Content:    TextContent("tool output"),
		},
	})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}

	if len(got) != 2 || got[0].Role != "assistant" || got[1].Role != "tool" {
		t.Fatalf("messages = %#v", got)
	}
	assistant := got[0].Content
	if len(assistant) != 3 || assistant[0].Type != "reasoning" || assistant[1].Type != "text" || assistant[2].Type != "tool-call" {
		t.Fatalf("assistant content = %#v", assistant)
	}
	if assistant[2].ToolCallID != "call-1" || assistant[2].ToolName != "lookup" || string(assistant[2].Input) != `{"query":"kimi"}` {
		t.Fatalf("tool call = %#v", assistant[2])
	}
	result := got[1].Content
	if len(result) != 1 || result[0].Type != "tool-result" || result[0].ToolName != "lookup" || result[0].Output == nil || result[0].Output.Value != "tool output" {
		t.Fatalf("tool result = %#v", result)
	}
}

func TestMarshaledCCRequestUsesExactStructuredHistory(t *testing.T) {
	converted, err := openAIToCC(&ChatRequest{
		Model: "m",
		Messages: []Message{
			{Role: "system", Content: TextContent("system")},
			{
				Role:             "assistant",
				Content:          TextContent("calling"),
				ReasoningContent: "think",
				ToolCalls: []ToolCall{{
					ID: "call-1", Type: "function",
					Function: CallFunc{Name: "lookup", Arguments: `{"id":12345678901234567890}`},
				}},
			},
			{Role: "tool", ToolCallID: "call-1", Content: TextContent("ok")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	converted.Config = CCConfig{
		WorkingDir:    "/",
		Date:          "2026-01-02",
		Environment:   "test",
		Structure:     []string{},
		RecentCommits: []any{},
	}
	encoded, err := json.Marshal(converted)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"config":{"workingDir":"/","date":"2026-01-02","environment":"test","structure":[],"isGitRepo":false,"currentBranch":"","mainBranch":"","gitStatus":"","recentCommits":[]},"memory":null,"taste":null,"skills":null,"permissionMode":"standard","params":{"model":"m","messages":[{"role":"assistant","content":[{"type":"reasoning","text":"think"},{"type":"text","text":"calling"},{"type":"tool-call","toolCallId":"call-1","toolName":"lookup","input":{"id":12345678901234567890}}]},{"role":"tool","content":[{"type":"tool-result","toolCallId":"call-1","toolName":"lookup","output":{"type":"text","value":"ok"}}]}],"tools":[],"system":"system","max_tokens":64000,"stream":true}}`
	if string(encoded) != want {
		t.Fatalf("CCRequest wire JSON changed:\n got: %s\nwant: %s", encoded, want)
	}
}

func TestAssistantToolCallUsesStructuredHistoryPart(t *testing.T) {
	got, err := contentToCC(Message{
		Role: "assistant",
		ToolCalls: []ToolCall{{
			ID:   "call-1",
			Type: "function",
			Function: CallFunc{
				Name:      "lookup",
				Arguments: `{"query":"kimi"}`,
			},
		}},
	})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}

	if len(got) != 1 || got[0].Type != "tool-call" {
		t.Fatalf("parts = %#v", got)
	}
	if got[0].ToolName != "lookup" || string(got[0].Input) != `{"query":"kimi"}` {
		t.Fatalf("tool call = %#v", got[0])
	}
}

func TestParseDataURL(t *testing.T) {
	mediaType, data, err := parseDataURL("data:image/jpeg;base64,YWJjMTIz")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if mediaType != "image/jpeg" || data != "YWJjMTIz" {
		t.Fatalf("got %q %q", mediaType, data)
	}

	if _, _, err := parseDataURL("https://example.com/image.png"); err == nil {
		t.Fatal("expected remote image URL to be rejected")
	}
}

func TestContentToCCRejectsInvalidToolArguments(t *testing.T) {
	_, err := contentToCC(Message{
		Role: "assistant",
		ToolCalls: []ToolCall{{
			ID:   "call-1",
			Type: "function",
			Function: CallFunc{
				Name:      "bad_tool",
				Arguments: "{not-json",
			},
		}},
	})
	var invalid *invalidRequestError
	if !errors.As(err, &invalid) || !strings.Contains(err.Error(), "invalid arguments") {
		t.Fatalf("error = %v, want invalidRequestError", err)
	}
}

func TestContentToCCRejectsNonObjectToolArguments(t *testing.T) {
	for _, arguments := range []string{`[]`, `null`, `"text"`, `42`, `{"ok":true} trailing`} {
		_, err := contentToCC(Message{Role: "assistant", ToolCalls: []ToolCall{{
			ID: "call-1", Function: CallFunc{Name: "bad_tool", Arguments: arguments},
		}}})
		if err == nil {
			t.Fatalf("arguments %q unexpectedly accepted", arguments)
		}
	}
}

func TestSystemContentPartsArePreserved(t *testing.T) {
	got := extractSystem([]Message{
		{
			Role: "system",
			Content: PartsContent(
				ContentPart{Type: "text", Text: "first"},
				ContentPart{Type: "text", Text: " second"},
			),
		},
		{Role: "developer", Content: TextContent("developer rule")},
	})
	if got != "first second\ndeveloper rule" {
		t.Fatalf("system = %q", got)
	}
}

func TestToolResultPreservesAllTextParts(t *testing.T) {
	parts, err := contentToCC(Message{
		Role:       "tool",
		Name:       "lookup",
		ToolCallID: "call-1",
		Content: PartsContent(
			ContentPart{Type: "text", Text: "first"},
			ContentPart{Type: "text", Text: " second"},
		),
	})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if len(parts) != 1 || parts[0].Type != "tool-result" || parts[0].Output == nil || parts[0].Output.Value != "first second" {
		t.Fatalf("parts = %#v", parts)
	}
}

func TestContentToCCRejectsRemoteImageURL(t *testing.T) {
	_, err := contentToCC(Message{
		Role: "user",
		Content: PartsContent(ContentPart{
			Type:     "image_url",
			ImageURL: &ImageURL{URL: "https://example.com/image.png"},
		}),
	})
	var invalid *invalidRequestError
	if !errors.As(err, &invalid) {
		t.Fatalf("error = %v, want invalidRequestError", err)
	}
}

func TestCCClientSendUsesRequestContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := NewCCClient("test-key", "http://127.0.0.1:1")
	_, _, err := client.Send(ctx, &ChatRequest{
		Model:    "test-model",
		Messages: []Message{{Role: "user", Content: TextContent("hello")}},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context canceled", err)
	}
}

func TestCCClientSendParsesTopLevelRateLimitError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.Header().Set("x-request-id", "req_123")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"message":"You've reached your 5-hour usage limit for your plan.","type":"server_error"}`)
	}))
	defer upstream.Close()

	client := NewCCClient("test-key", upstream.URL)
	_, _, err := client.Send(context.Background(), &ChatRequest{
		Model:    "test-model",
		Messages: []Message{{Role: "user", Content: TextContent("hello")}},
	})

	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) {
		t.Fatalf("error = %T %v, want upstreamAPIError", err, err)
	}
	if upstreamErr.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", upstreamErr.Status)
	}
	if upstreamErr.Type != "rate_limit_error" || upstreamErr.Code != "rate_limit_exceeded" {
		t.Fatalf("normalized error = %#v", upstreamErr)
	}
	if upstreamErr.Message != "You've reached your 5-hour usage limit for your plan." {
		t.Fatalf("message = %q", upstreamErr.Message)
	}
	if upstreamErr.RetryAfter != "120" || upstreamErr.RequestID != "req_123" {
		t.Fatalf("headers = %#v", upstreamErr)
	}
}

func TestRetryAfterFromRateLimitMessage(t *testing.T) {
	now := time.Date(2026, time.July, 21, 23, 55, 32, 351_000_000, time.UTC)
	got := retryAfterFromRateLimit(0, "Your limit resets at 2026-07-21T23:57:32.351Z. Please wait.", now)
	if got != "120" {
		t.Fatalf("Retry-After = %q, want 120", got)
	}
}

func TestCCClientSendPreservesNestedUpstreamErrorCode(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"RATE_LIMITED","message":"window exhausted","type":"server_error"}}`)
	}))
	defer upstream.Close()

	client := NewCCClient("test-key", upstream.URL)
	_, _, err := client.Send(context.Background(), &ChatRequest{
		Model:    "test-model",
		Messages: []Message{{Role: "user", Content: TextContent("hello")}},
	})

	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) {
		t.Fatalf("error = %T %v, want upstreamAPIError", err, err)
	}
	if upstreamErr.Code != "RATE_LIMITED" || upstreamErr.Type != "rate_limit_error" || upstreamErr.Message != "window exhausted" {
		t.Fatalf("normalized error = %#v", upstreamErr)
	}
}

func TestParseStreamEventsRejectsMalformedData(t *testing.T) {
	tests := []string{
		"data: not-json\n\n",
		`data: {"type":"tool-call","toolCallId":"call_bad","toolName":"bash","input":{"command":"echo unsafe"}} garbage` + "\n\n",
		`data: {"type":"tool-call","toolCallId":"call_bad","toolName":"bash","input":{"command":"echo unsafe"}} {"type":"finish"}` + "\n\n",
	}
	for _, input := range tests {
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(input))}
		called := false
		err := ParseStreamEvents(resp, func(ev CCStreamEvent) error {
			called = true
			return nil
		})
		if err == nil || called {
			t.Fatalf("input %q: err = %v, callback called = %v; want rejection before callback", input, err, called)
		}
	}
}

// TestUpstreamClientIdentityHeaders pins the headers the gateway presents to
// Command Code. The generation path and the quota path must agree, otherwise
// the upstream sees two different clients under one API key.
func TestUpstreamClientIdentityHeaders(t *testing.T) {
	var got http.Header
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewCCClient("cc-key", srv.URL)
	req := &ChatRequest{
		Model:    "claude-sonnet-4-5",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	}
	resp, _, err := client.Send(context.Background(), req)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	resp.Body.Close()

	if gotPath != "/v1/generate" {
		t.Errorf("path = %q, want /v1/generate", gotPath)
	}

	want := map[string]string{
		"x-command-code-version": ccCLIVersion,
		"x-cli-environment":      ccCLIEnvironment,
		"x-project-slug":         ccProjectSlug,
		"x-taste-learning":       ccTasteLearning,
		"User-Agent":             ccUserAgent,
		"Authorization":          "Bearer cc-key",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, got.Get(k), v)
		}
	}

	sid := got.Get("x-session-id")
	if !isUUID(sid) {
		t.Errorf("x-session-id = %q, want valid UUID", sid)
	}
	if threadID, _ := gotBody["threadId"].(string); threadID != sid {
		t.Errorf("body.threadId = %q, want %q (matching x-session-id)", threadID, sid)
	}

	// Non-generate API headers (setCCHeaders) must omit session/project/taste headers,
	// matching official command-code's buildCommandApiHeaders.
	apiHeaders := make(http.Header)
	setCCHeaders(apiHeaders, "cc-key")
	for _, omitted := range []string{"x-session-id", "x-project-slug", "x-taste-learning"} {
		if v := apiHeaders.Get(omitted); v != "" {
			t.Errorf("setCCHeaders should not set %s, got %q", omitted, v)
		}
	}

	// The reported CLI version must track a real command-code release rather
	// than drifting arbitrarily; keep it parseable as a dotted version.
	if !strings.Contains(ccCLIVersion, ".") {
		t.Errorf("ccCLIVersion = %q, want a dotted version", ccCLIVersion)
	}
}

func TestPerConversationSessionIDAffinity(t *testing.T) {
	var sessions []string
	var threads []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessions = append(sessions, r.Header.Get("x-session-id"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		tid, _ := body["threadId"].(string)
		threads = append(threads, tid)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewCCClient("cc-key", srv.URL)
	send := func(ctx context.Context, req *ChatRequest) {
		t.Helper()
		resp, _, err := client.Send(ctx, req)
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		resp.Body.Close()
	}

	// Turn 1 and Turn 2 of the same conversation must keep the exact same session ID.
	send(context.Background(), &ChatRequest{
		Model: "claude-sonnet-4-5",
		Messages: []Message{
			{Role: "system", Content: TextContent("you are helpful")},
			{Role: "user", Content: TextContent("first question")},
		},
	})
	send(context.Background(), &ChatRequest{
		Model: "claude-sonnet-4-5",
		Messages: []Message{
			{Role: "system", Content: TextContent("you are helpful")},
			{Role: "user", Content: TextContent("first question")},
			{Role: "assistant", Content: TextContent("first answer")},
			{Role: "user", Content: TextContent("follow-up question")},
		},
	})

	// A different conversation must get a distinct session ID.
	send(context.Background(), &ChatRequest{
		Model: "claude-sonnet-4-5",
		Messages: []Message{
			{Role: "system", Content: TextContent("you are helpful")},
			{Role: "user", Content: TextContent("unrelated conversation")},
		},
	})

	// Explicit prompt_cache_key pins the session ID across different messages.
	send(context.Background(), &ChatRequest{
		Model:          "claude-sonnet-4-5",
		PromptCacheKey: "workspace-cache-slot-1",
		Messages:       []Message{{Role: "user", Content: TextContent("msg A")}},
	})
	send(context.Background(), &ChatRequest{
		Model:          "claude-sonnet-4-5",
		PromptCacheKey: "workspace-cache-slot-1",
		Messages:       []Message{{Role: "user", Content: TextContent("msg B")}},
	})

	// Explicit X-Session-Id UUID header is passed through verbatim (lowercased).
	const explicitUUID = "11111111-2222-4333-8444-555555555555"
	send(withSessionID(context.Background(), strings.ToUpper(explicitUUID)), &ChatRequest{
		Model:    "claude-sonnet-4-5",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	})

	if len(sessions) != 6 || len(threads) != 6 {
		t.Fatalf("captured %d sessions / %d threads, want 6", len(sessions), len(threads))
	}
	for i := range sessions {
		if !isUUID(sessions[i]) {
			t.Errorf("request %d x-session-id = %q, want valid UUID", i, sessions[i])
		}
		if threads[i] != sessions[i] {
			t.Errorf("request %d threadId = %q, want %q", i, threads[i], sessions[i])
		}
	}
	if sessions[0] != sessions[1] {
		t.Errorf("multi-turn conversation changed session ID: turn1=%q turn2=%q", sessions[0], sessions[1])
	}
	if sessions[0] == sessions[2] {
		t.Errorf("unrelated conversations collided on session ID: %q", sessions[0])
	}
	if sessions[3] != sessions[4] {
		t.Errorf("same prompt_cache_key produced different session IDs: %q vs %q", sessions[3], sessions[4])
	}
	if sessions[5] != explicitUUID {
		t.Errorf("explicit UUID header = %q, want %q", sessions[5], explicitUUID)
	}
}

func TestCCClientSendOmitsSessionIdentityWhenDisabled(t *testing.T) {
	var got http.Header
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewCCClient("cc-key", srv.URL)
	client.SetSessionIDDisabled(true)

	req := &ChatRequest{
		Model:    "claude-sonnet-4-5",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	}
	resp, _, err := client.Send(context.Background(), req)
	if err != nil {
		t.Fatalf("Send with session identity disabled: %v", err)
	}
	resp.Body.Close()

	if sid := got.Get("x-session-id"); sid != "" {
		t.Errorf("x-session-id = %q, want omitted", sid)
	}
	if _, ok := gotBody["threadId"]; ok {
		t.Errorf("body.threadId = %v, want omitted", gotBody["threadId"])
	}
	if got.Get("x-project-slug") != ccProjectSlug {
		t.Errorf("x-project-slug = %q, want %q", got.Get("x-project-slug"), ccProjectSlug)
	}
	if got.Get("x-taste-learning") != ccTasteLearning {
		t.Errorf("x-taste-learning = %q, want %q", got.Get("x-taste-learning"), ccTasteLearning)
	}

	// Turning the setting back off restores the session identity.
	got = nil
	gotBody = nil
	client.SetSessionIDDisabled(false)
	resp, _, err = client.Send(context.Background(), req)
	if err != nil {
		t.Fatalf("Send with session identity enabled: %v", err)
	}
	resp.Body.Close()

	sid := got.Get("x-session-id")
	if !isUUID(sid) {
		t.Errorf("x-session-id = %q, want valid UUID after re-enabling", sid)
	}
	if threadID, _ := gotBody["threadId"].(string); threadID != sid {
		t.Errorf("body.threadId = %q, want %q after re-enabling", threadID, sid)
	}
}

func TestOpenAIToCCTemperature(t *testing.T) {
	zero := 0.0
	mid := 0.7
	max := 2.0
	neg := -0.1
	tooHigh := 2.5

	for _, tt := range []struct {
		name    string
		temp    *float64
		want    *float64
		wantErr bool
	}{
		{name: "omitted", temp: nil, want: nil},
		{name: "zero preserved", temp: &zero, want: &zero},
		{name: "mid", temp: &mid, want: &mid},
		{name: "max", temp: &max, want: &max},
		{name: "negative rejected", temp: &neg, wantErr: true},
		{name: "above 2 rejected", temp: &tooHigh, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := openAIToCC(&ChatRequest{
				Model:       "m",
				Messages:    []Message{{Role: "user", Content: TextContent("hi")}},
				Temperature: tt.temp,
			})
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			raw, err := json.Marshal(got.Params)
			if err != nil {
				t.Fatalf("marshal params: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal params: %v", err)
			}
			if tt.want == nil {
				if _, ok := decoded["temperature"]; ok {
					t.Fatalf("expected temperature omitted, got %s", raw)
				}
				return
			}
			v, ok := decoded["temperature"].(float64)
			if !ok || v != *tt.want {
				t.Fatalf("wire temperature = %v (ok=%v), want %v", decoded["temperature"], ok, *tt.want)
			}
		})
	}
}

func TestOpenAIToCCToolChoiceAndWireFormat(t *testing.T) {
	tools := []Tool{
		{Type: "function", Function: ToolFunction{Name: "read_file", Description: "read", Parameters: map[string]any{"type": "object"}}},
		{Type: "function", Function: ToolFunction{Name: "write_file", Description: "write"}},
	}

	t.Run("none clears tools", func(t *testing.T) {
		got, err := openAIToCC(&ChatRequest{
			Model:      "m",
			Messages:   []Message{{Role: "user", Content: TextContent("hi")}},
			Tools:      tools,
			ToolChoice: json.RawMessage(`"none"`),
		})
		if err != nil {
			t.Fatalf("openAIToCC: %v", err)
		}
		if len(got.Params.Tools) != 0 {
			t.Fatalf("tools = %#v, want empty", got.Params.Tools)
		}
	})

	t.Run("named function narrows tools and omits type field", func(t *testing.T) {
		got, err := openAIToCC(&ChatRequest{
			Model:      "m",
			Messages:   []Message{{Role: "user", Content: TextContent("hi")}},
			Tools:      tools,
			ToolChoice: json.RawMessage(`{"type":"function","function":{"name":"write_file"}}`),
		})
		if err != nil {
			t.Fatalf("openAIToCC: %v", err)
		}
		if len(got.Params.Tools) != 1 || got.Params.Tools[0].Name != "write_file" {
			t.Fatalf("tools = %#v, want only write_file", got.Params.Tools)
		}
		raw, _ := json.Marshal(got.Params.Tools[0])
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal tool: %v", err)
		}
		if _, hasType := decoded["type"]; hasType {
			t.Fatalf("tool wire JSON should omit top-level type field to match official CLI: %s", raw)
		}
	})

	t.Run("unknown function rejected", func(t *testing.T) {
		_, err := openAIToCC(&ChatRequest{
			Model:      "m",
			Messages:   []Message{{Role: "user", Content: TextContent("hi")}},
			Tools:      tools,
			ToolChoice: json.RawMessage(`{"type":"function","function":{"name":"missing"}}`),
		})
		if err == nil {
			t.Fatal("expected error for unknown tool_choice function")
		}
	})

	t.Run("unsupported mode rejected", func(t *testing.T) {
		_, err := openAIToCC(&ChatRequest{
			Model:      "m",
			Messages:   []Message{{Role: "user", Content: TextContent("hi")}},
			Tools:      tools,
			ToolChoice: json.RawMessage(`"bogus"`),
		})
		if err == nil {
			t.Fatal("expected error for unsupported tool_choice mode")
		}
	})
}

func TestOpenAIToCCImageAndEnvironmentWireFormat(t *testing.T) {
	const dataURL = "data:image/png;base64,QUJD"
	got, err := openAIToCC(&ChatRequest{
		Model: "m",
		Messages: []Message{{
			Role: "user",
			Content: MessageContent{parts: []ContentPart{
				{Type: "image_url", ImageURL: &ImageURL{URL: dataURL}},
			}},
		}},
	})
	if err != nil {
		t.Fatalf("openAIToCC: %v", err)
	}
	if strings.Contains(got.Config.Environment, "Go proxy") {
		t.Fatalf("config.environment leaked proxy identity: %q", got.Config.Environment)
	}
	if got.Memory != nil || got.Taste != nil || got.Skills != nil {
		t.Fatalf("memory/taste/skills must be nil, got %v/%v/%v", got.Memory, got.Taste, got.Skills)
	}
	if len(got.Params.Messages) != 1 || len(got.Params.Messages[0].Content) != 1 {
		t.Fatalf("unexpected messages: %#v", got.Params.Messages)
	}
	part := got.Params.Messages[0].Content[0]
	if part.Type != "image" || part.Image != dataURL || part.MimeType != "image/png" {
		t.Fatalf("image wire part = %#v, want official {type:image, image:%q, mimeType:image/png}", part, dataURL)
	}
}

func TestContentPartNormalizesImageShapes(t *testing.T) {
	const dataURL = "data:image/png;base64,QUJD"
	cases := []struct {
		name string
		raw  string
	}{
		{"openai object", `{"type":"image_url","image_url":{"url":"` + dataURL + `","detail":"high"}}`},
		{"openai string", `{"type":"image_url","image_url":"` + dataURL + `"}`},
		{"responses input_image", `{"type":"input_image","image_url":"` + dataURL + `"}`},
		{"anthropic source", `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var part ContentPart
			if err := json.Unmarshal([]byte(c.raw), &part); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if part.Type != "image_url" || part.ImageURL == nil || part.ImageURL.URL != dataURL {
				t.Fatalf("normalized part = %#v, want type=image_url url=%q", part, dataURL)
			}
		})
	}
}

func TestCCClientDoSendPassesXCmdZdrHeader(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewCCClient("cc-key", srv.URL)
	client.SetZDRMode(ZDRPassthrough)
	ctx := withCmdZdr(context.Background(), "zdr-enabled")
	req := &ChatRequest{
		Model:    "deepseek/deepseek-v4-flash",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	}
	resp, _, err := client.Send(ctx, req)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	resp.Body.Close()

	if got.Get("X-Cmd-Zdr") != "1" {
		t.Errorf("X-Cmd-Zdr = %q, want %q", got.Get("X-Cmd-Zdr"), "1")
	}
	if len(got.Values("X-Cmd-Zdr")) != 1 {
		t.Errorf("X-Cmd-Zdr count = %d, want exactly 1", len(got.Values("X-Cmd-Zdr")))
	}
}

func TestCCClientDoSendOmitsXCmdZdrHeaderWhenNotProvided(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewCCClient("cc-key", srv.URL)
	req := &ChatRequest{
		Model:    "deepseek/deepseek-v4-flash",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	}
	resp, _, err := client.Send(context.Background(), req)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	resp.Body.Close()

	if _, ok := got["X-Cmd-Zdr"]; ok {
		t.Errorf("X-Cmd-Zdr should not be present, got: %v", got["X-Cmd-Zdr"])
	}
}

func TestCCClientSendZDRPrecedenceAndFailover(t *testing.T) {
	type seenReq struct {
		auth string
		zdr  string
		has  bool
	}
	var seen []seenReq
	failFirst := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, has := r.Header["X-Cmd-Zdr"]
		seen = append(seen, seenReq{
			auth: r.Header.Get("Authorization"),
			zdr:  r.Header.Get("X-Cmd-Zdr"),
			has:  has,
		})
		if failFirst && len(seen) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limited"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	req := &ChatRequest{
		Model:    "deepseek/deepseek-v4-flash",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	}

	t.Run("global on with inherit/on/off accounts ignores client header", func(t *testing.T) {
		ctx := withCmdZdr(context.Background(), "custom-zdr")
		for _, tc := range []struct {
			acct    AccountConfig
			wantHas bool
			wantZDR string
		}{
			{AccountConfig{Name: "inherit", APIKey: "key-inherit", ZDR: ZDRInherit}, true, "1"},
			{AccountConfig{Name: "forced-off", APIKey: "key-off", ZDR: ZDROff}, false, ""},
			{AccountConfig{Name: "forced-on", APIKey: "key-on", ZDR: ZDROn}, true, "1"},
		} {
			pool := NewAccountPool([]AccountConfig{tc.acct})
			client := NewCCClientWithPool(pool, srv.URL)
			client.SetZDRMode(ZDROn)
			seen = nil
			failFirst = false

			resp, _, err := client.Send(ctx, req)
			if err != nil {
				t.Fatalf("Send(%s): %v", tc.acct.Name, err)
			}
			resp.Body.Close()
			if len(seen) != 1 || seen[0].has != tc.wantHas || seen[0].zdr != tc.wantZDR {
				t.Errorf("%s with global on: %+v, want has=%v zdr=%q", tc.acct.Name, seen, tc.wantHas, tc.wantZDR)
			}
		}
	})

	t.Run("global off ignores client header for inherit accounts", func(t *testing.T) {
		ctx := withCmdZdr(context.Background(), "custom-zdr")
		for _, tc := range []struct {
			acct    AccountConfig
			wantHas bool
			wantZDR string
		}{
			{AccountConfig{Name: "inherit", APIKey: "key-inherit", ZDR: ZDRInherit}, false, ""},
			{AccountConfig{Name: "forced-on", APIKey: "key-on", ZDR: ZDROn}, true, "1"},
			{AccountConfig{Name: "forced-off", APIKey: "key-off", ZDR: ZDROff}, false, ""},
		} {
			pool := NewAccountPool([]AccountConfig{tc.acct})
			client := NewCCClientWithPool(pool, srv.URL)
			client.SetZDRMode(ZDROff)
			seen = nil
			failFirst = false

			resp, _, err := client.Send(ctx, req)
			if err != nil {
				t.Fatalf("Send(%s): %v", tc.acct.Name, err)
			}
			resp.Body.Close()
			if len(seen) != 1 || seen[0].has != tc.wantHas || seen[0].zdr != tc.wantZDR {
				t.Errorf("%s with global off: %+v, want has=%v zdr=%q", tc.acct.Name, seen, tc.wantHas, tc.wantZDR)
			}
		}
	})

	t.Run("global passthrough forwards client header for inherit and survives failover", func(t *testing.T) {
		pool := NewAccountPool([]AccountConfig{
			{Name: "first-off", APIKey: "key-1", ZDR: ZDROff},
			{Name: "second-inherit", APIKey: "key-2", ZDR: ZDRInherit},
		})
		client := NewCCClientWithPool(pool, srv.URL)
		client.SetZDRMode(ZDRPassthrough)
		seen = nil
		failFirst = true

		ctx := withCmdZdr(context.Background(), "custom-zdr")
		resp, acct, err := client.Send(ctx, req)
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		resp.Body.Close()
		if acct == nil {
			t.Fatal("expected non-nil surviving account")
		}
		if len(seen) != 2 {
			t.Fatalf("seen = %d, want 2 (initial attempt + failover)", len(seen))
		}
		byAuth := map[string]seenReq{}
		for _, s := range seen {
			byAuth[s.auth] = s
		}
		if offReq, ok := byAuth["Bearer key-1"]; !ok || offReq.has {
			t.Errorf("forced-off attempt got %+v (ok=%v), want no X-Cmd-Zdr", offReq, ok)
		}
		if inhReq, ok := byAuth["Bearer key-2"]; !ok || !inhReq.has || inhReq.zdr != "1" {
			t.Errorf("inherit attempt got %+v (ok=%v), want X-Cmd-Zdr=1", inhReq, ok)
		}

		// When client omits X-Cmd-Zdr under passthrough, inherit account omits it too.
		seen = nil
		failFirst = false
		resp, _, err = client.Send(context.Background(), req)
		if err != nil {
			t.Fatalf("Send without header: %v", err)
		}
		resp.Body.Close()
		if len(seen) != 1 || seen[0].has {
			t.Errorf("without client header got %+v, want no X-Cmd-Zdr", seen)
		}
	})
}

func TestCCClientStickyAccountRoutingAndFailover(t *testing.T) {
	var failKey string
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		auths = append(auths, auth)
		if failKey != "" && auth == "Bearer "+failKey {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limited"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	pool := NewAccountPool([]AccountConfig{
		{Name: "acct-a", APIKey: "key-a"},
		{Name: "acct-b", APIKey: "key-b"},
		{Name: "acct-c", APIKey: "key-c"},
	})
	client := NewCCClientWithPool(pool, srv.URL)

	// Multi-turn conversation must stick to the same account across turns.
	turn1 := &ChatRequest{
		Model: "claude-sonnet-4-5",
		Messages: []Message{
			{Role: "system", Content: TextContent("sys")},
			{Role: "user", Content: TextContent("hello sticky")},
		},
	}
	turn2 := &ChatRequest{
		Model: "claude-sonnet-4-5",
		Messages: []Message{
			{Role: "system", Content: TextContent("sys")},
			{Role: "user", Content: TextContent("hello sticky")},
			{Role: "assistant", Content: TextContent("hi there")},
			{Role: "user", Content: TextContent("turn two")},
		},
	}

	resp1, acct1, err := client.Send(context.Background(), turn1)
	if err != nil {
		t.Fatalf("turn1 Send: %v", err)
	}
	resp1.Body.Close()

	resp2, acct2, err := client.Send(context.Background(), turn2)
	if err != nil {
		t.Fatalf("turn2 Send: %v", err)
	}
	resp2.Body.Close()

	if acct1.APIKey != acct2.APIKey {
		t.Fatalf("multi-turn switched accounts: turn1=%s turn2=%s", acct1.Name, acct2.Name)
	}

	// When the sticky account hits 429, Send must fail over to the next account.
	failKey = acct1.APIKey
	resp3, acct3, err := client.Send(context.Background(), turn2)
	if err != nil {
		t.Fatalf("turn3 failover Send: %v", err)
	}
	resp3.Body.Close()

	if acct3.APIKey == acct1.APIKey {
		t.Fatalf("expected failover away from %s, still got %s", acct1.Name, acct3.Name)
	}
}

func TestNormalizerCacheWriteTokensAndAbort(t *testing.T) {
	t.Run("cache-write-tokens fills zero finish cacheWriteTokens", func(t *testing.T) {
		n := newCCEventNormalizer()
		if _, err := n.Consume(CCStreamEvent{Type: "cache-write-tokens", CacheWriteTokens: 4321}); err != nil {
			t.Fatalf("cache-write-tokens: %v", err)
		}
		if _, err := n.Consume(CCStreamEvent{
			Type:         "finish",
			FinishReason: "stop",
			TotalUsage: &CCUsage{
				InputTokens:       100,
				OutputTokens:      20,
				InputTokenDetails: &CCTokenDetails{CacheReadTokens: 50, CacheWriteTokens: 0},
			},
		}); err != nil {
			t.Fatalf("finish: %v", err)
		}
		_, _, cacheRead, cacheWrite := n.FinalUsage()
		if cacheRead != 50 || cacheWrite != 4321 {
			t.Fatalf("cacheRead=%d cacheWrite=%d, want 50/4321", cacheRead, cacheWrite)
		}
	})

	t.Run("abort returns error", func(t *testing.T) {
		n := newCCEventNormalizer()
		if _, err := n.Consume(CCStreamEvent{Type: "abort"}); err == nil {
			t.Fatal("expected error for abort event")
		}
	})
}

func TestOpenAIToCCRejectsUnsupportedN(t *testing.T) {
	one := 1
	two := 2
	zero := 0
	if _, err := openAIToCC(&ChatRequest{
		Model:    "m",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
		N:        &one,
	}); err != nil {
		t.Fatalf("n=1 should succeed: %v", err)
	}
	for _, n := range []*int{&two, &zero} {
		if _, err := openAIToCC(&ChatRequest{
			Model:    "m",
			Messages: []Message{{Role: "user", Content: TextContent("hi")}},
			N:        n,
		}); err == nil {
			t.Fatalf("n=%d should be rejected", *n)
		}
	}
}

func TestOpenAIToCCModelCatalogGuardsAndAliasResolution(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	setModelCatalog([]ModelInfo{
		{
			ID:               "claude-sonnet-4-6",
			Aliases:          []string{"sonnet"},
			MaxOutputTokens:  16384,
			ReasoningEfforts: []string{"low", "medium", "high"},
		},
		{
			ID:              "qwen-long-out",
			MaxOutputTokens: 262144,
		},
	})

	// Alias resolves to unprefixed catalog ID without adding anthropic/ prefix,
	// and default 64k max_tokens clamps down to MaxOutputTokens (16384).
	got, err := openAIToCC(&ChatRequest{
		Model:           "sonnet",
		Messages:        []Message{{Role: "user", Content: TextContent("hi")}},
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatalf("openAIToCC(sonnet): %v", err)
	}
	if got.Params.Model != "claude-sonnet-4-6" {
		t.Fatalf("model = %q, want claude-sonnet-4-6", got.Params.Model)
	}
	if got.Params.MaxTokens != 16384 {
		t.Fatalf("max_tokens = %d, want 16384", got.Params.MaxTokens)
	}

	// Unsupported reasoning_effort for catalog model returns invalidRequestError (400).
	_, err = openAIToCC(&ChatRequest{
		Model:           "claude-sonnet-4-6",
		Messages:        []Message{{Role: "user", Content: TextContent("hi")}},
		ReasoningEffort: "xhigh",
	})
	var invalid *invalidRequestError
	if !errors.As(err, &invalid) {
		t.Fatalf("expected invalidRequestError for unsupported reasoning_effort, got %v", err)
	}

	// Model with MaxOutputTokens > 200k allows up to catalog MaxOutputTokens.
	gotLong, err := openAIToCC(&ChatRequest{
		Model:     "qwen-long-out",
		Messages:  []Message{{Role: "user", Content: TextContent("hi")}},
		MaxTokens: 250000,
	})
	if err != nil {
		t.Fatalf("openAIToCC(qwen-long-out): %v", err)
	}
	if gotLong.Params.MaxTokens != 250000 {
		t.Fatalf("max_tokens = %d, want 250000", gotLong.Params.MaxTokens)
	}
}

func TestMessagesToCCHoistsToolResultImages(t *testing.T) {
	const tinyPNG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	msgs, err := messagesToCC([]Message{
		{
			Role: "assistant",
			ToolCalls: []ToolCall{
				{ID: "call-1", Type: "function", Function: CallFunc{Name: "screenshot", Arguments: "{}"}},
				{ID: "call-2", Type: "function", Function: CallFunc{Name: "inspect", Arguments: "{}"}},
			},
		},
		{
			Role:       "tool",
			ToolCallID: "call-1",
			Content: PartsContent(
				ContentPart{Type: "text", Text: "captured:"},
				ContentPart{Type: "image_url", ImageURL: &ImageURL{URL: tinyPNG}},
			),
		},
		{
			Role:       "tool",
			ToolCallID: "call-2",
			Content: PartsContent(
				ContentPart{Type: "image_url", ImageURL: &ImageURL{URL: tinyPNG}},
			),
		},
		{Role: "user", Content: TextContent("describe both")},
	})
	if err != nil {
		t.Fatalf("messagesToCC: %v", err)
	}
	// Expected: assistant, tool(call-1), tool(call-2), hoisted user(2 images), original user
	if len(msgs) != 5 {
		t.Fatalf("len(msgs) = %d, want 5: %+v", len(msgs), msgs)
	}
	if msgs[1].Role != "tool" || msgs[1].Content[0].Output == nil ||
		msgs[1].Content[0].Output.Value != "captured:\n[image 1 attached below]" {
		t.Fatalf("tool 1 = %+v", msgs[1])
	}
	if msgs[2].Role != "tool" || msgs[2].Content[0].Output == nil ||
		msgs[2].Content[0].Output.Value != "[image 2 attached below]" {
		t.Fatalf("tool 2 = %+v", msgs[2])
	}
	if msgs[3].Role != "user" || len(msgs[3].Content) != 2 ||
		msgs[3].Content[0].Type != "image" || msgs[3].Content[1].Type != "image" {
		t.Fatalf("hoisted user message = %+v", msgs[3])
	}
}

func TestCCClientSendZDRNormalizationAndModelGuard(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	zdrFalse := false
	setModelCatalog([]ModelInfo{
		{ID: "non-zdr-model", ZDR: &zdrFalse},
	})

	var sawZDR []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, has := r.Header["X-Cmd-Zdr"]
		sawZDR = append(sawZDR, has)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewCCClient("cc-key", srv.URL)
	client.SetZDRMode(ZDRPassthrough)

	req := &ChatRequest{
		Model:    "non-zdr-model",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	}

	// Client sends X-Cmd-Zdr: true -> normalized to "1" -> rejected 400 for non-ZDR model.
	_, _, err := client.Send(withCmdZdr(context.Background(), "true"), req)
	var invalid *invalidRequestError
	if !errors.As(err, &invalid) {
		t.Fatalf("expected invalidRequestError for ZDR-unsupported model, got %v", err)
	}
	if len(sawZDR) != 0 {
		t.Fatalf("upstream should not be called when ZDR model check fails, saw=%v", sawZDR)
	}

	// Client sends "0" or "false" -> ZDR disabled -> allowed and X-Cmd-Zdr omitted.
	for _, val := range []string{"0", "false", "FALSE"} {
		sawZDR = nil
		resp, _, err := client.Send(withCmdZdr(context.Background(), val), req)
		if err != nil {
			t.Fatalf("Send(ZDR=%q): %v", val, err)
		}
		resp.Body.Close()
		if len(sawZDR) != 1 || sawZDR[0] {
			t.Fatalf("ZDR=%q should disable X-Cmd-Zdr header, saw=%v", val, sawZDR)
		}
	}
}

func TestShouldFailoverExpandedStatusesAndCodes(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&upstreamAPIError{Status: http.StatusRequestTimeout, Message: "timeout"}, true},
		{&upstreamAPIError{Status: http.StatusBadRequest, Message: "Insufficient credits"}, true},
		{&upstreamAPIError{Status: http.StatusPaymentRequired, Code: "PREMIUM_CREDITS_EXHAUSTED", Message: "out"}, true},
		{&upstreamAPIError{Status: http.StatusBadRequest, Code: "MODEL_NOT_IN_PLAN", Message: "upgrade"}, true},
		{&upstreamAPIError{Status: http.StatusPaymentRequired, Code: "USAGE_EXCEEDED", Message: "cap"}, true},
		{&upstreamAPIError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "bad schema"}, false},
		{&upstreamAPIError{Status: http.StatusPaymentRequired, Message: "card declined"}, false},
	}
	for _, tc := range cases {
		if got := shouldFailover(tc.err); got != tc.want {
			t.Fatalf("shouldFailover(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestCCClientSendContextCancelDoesNotRecordFailure(t *testing.T) {
	pool := poolWithKeys("key-a")
	acct := pool.Get(accountID("key-a"))
	client := NewCCClientWithPool(pool, "http://127.0.0.1:1")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := client.Send(ctx, chatRequestForTest())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if acct.Errors.Load() != 0 || acct.View().LastError != "" {
		t.Fatalf("context cancel should not record failure: errors=%d view=%+v", acct.Errors.Load(), acct.View())
	}

	ctx2, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	_, _, err2 := client.Send(ctx2, chatRequestForTest())
	if !errors.Is(err2, context.DeadlineExceeded) {
		t.Fatalf("err2 = %v, want context.DeadlineExceeded", err2)
	}
	if acct.Errors.Load() != 0 || acct.View().LastError != "" {
		t.Fatalf("context deadline exceeded should not record failure: errors=%d view=%+v", acct.Errors.Load(), acct.View())
	}
}

func TestCCClientSendQuotaFilteringAndSubSecondRateLimitWait(t *testing.T) {
	t.Cleanup(func() { setModelCatalog(nil) })
	setModelCatalog([]ModelInfo{
		{ID: "anthropic/claude-opus-4-6", Category: "premium"},
	})

	var usedKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		usedKeys = append(usedKeys, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	pool := poolWithKeys("key-go", "key-pro")
	usage := &UsageTracker{}
	usage.SetQuota(accountID("key-go"), &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-go"}})
	usage.SetQuota(accountID("key-pro"), &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-pro"}})

	client := NewCCClientWithPool(pool, srv.URL)
	client.Quota = NewQuotaService(client, pool, usage)

	for i := 0; i < 4; i++ {
		resp, acct, err := client.Send(context.Background(), &ChatRequest{
			Model:    "anthropic/claude-opus-4-6",
			Messages: []Message{{Role: "user", Content: TextContent("hi")}},
		})
		if err != nil {
			t.Fatalf("Send[%d]: %v", i, err)
		}
		resp.Body.Close()
		if acct.APIKey != "key-pro" {
			t.Fatalf("Send[%d] picked %s, want key-pro", i, acct.APIKey)
		}
	}

	// If no account is allowed by plan, fall back to full candidate order.
	usage.SetQuota(accountID("key-pro"), &QuotaSnapshot{Plan: &QuotaPlan{PlanID: "individual-go"}})
	usedKeys = nil
	resp, _, err := client.Send(context.Background(), &ChatRequest{
		Model:    "anthropic/claude-opus-4-6",
		Messages: []Message{{Role: "user", Content: TextContent("hi")}},
	})
	if err != nil {
		t.Fatalf("Send fallback: %v", err)
	}
	resp.Body.Close()
	if len(usedKeys) != 1 {
		t.Fatalf("expected fallback to try an account, usedKeys=%v", usedKeys)
	}

	// Sub-second positive wait must round up to 1 second in Retry-After.
	for _, k := range []string{"key-go", "key-pro"} {
		a := pool.Get(accountID(k))
		a.mu.Lock()
		a.rateLimitedUntil = time.Now().Add(350 * time.Millisecond)
		a.mu.Unlock()
	}
	_, _, err = client.Send(context.Background(), chatRequestForTest())
	var upErr *upstreamAPIError
	if !errors.As(err, &upErr) || upErr.Status != http.StatusTooManyRequests {
		t.Fatalf("err = %v, want 429", err)
	}
	if upErr.RetryAfter != "1" {
		t.Fatalf("RetryAfter = %q, want \"1\" for sub-second wait", upErr.RetryAfter)
	}
}

func TestNormalizeUpstreamErrorRateLimitedCodeAndLBRequestID(t *testing.T) {
	header := http.Header{}
	header.Set("lb-request-id", "lb_999")
	reset := float64(time.Now().Add(15 * time.Second).Unix())
	body, _ := json.Marshal(map[string]any{
		"code":      "RATE_LIMITED",
		"message":   "slow down",
		"rateLimit": map[string]any{"reset": reset},
	})
	got := normalizeUpstreamError(http.StatusBadGateway, body, header)
	if got.RequestID != "lb_999" {
		t.Fatalf("RequestID = %q, want lb_999", got.RequestID)
	}
	if got.RetryAfter == "" || got.RetryAfter == "0" {
		t.Fatalf("RetryAfter = %q, expected positive seconds from rateLimit.reset", got.RetryAfter)
	}
}

func TestNormalizerProviderExecutedAndProviderMetadata(t *testing.T) {
	n := newCCEventNormalizer()

	// Server-executed tool-call must not be emitted to the client.
	if _, err := n.Consume(CCStreamEvent{
		Type:             "tool-call",
		ToolCallID:       "srv-1",
		ToolName:         "web_search",
		Input:            map[string]any{"query": "go"},
		ProviderExecuted: true,
	}); err != nil {
		t.Fatalf("server tool-call: %v", err)
	}

	// Client tool-call must still be emitted.
	if _, err := n.Consume(CCStreamEvent{
		Type:       "tool-call",
		ToolCallID: "cli-1",
		ToolName:   "read_file",
		Input:      map[string]any{"path": "main.go"},
	}); err != nil {
		t.Fatalf("client tool-call: %v", err)
	}

	events, err := n.Consume(CCStreamEvent{
		Type:         "finish",
		FinishReason: "pause_turn",
		TotalUsage: &CCUsage{
			InputTokens:  100,
			OutputTokens: 20,
		},
	})
	if err != nil {
		t.Fatalf("finish(pause_turn): %v", err)
	}

	// provider-metadata arriving after finish backfills cacheWrite when 0.
	rawMeta := `{"type":"provider-metadata","providerMetadata":{"anthropic":{"usage":{"cache_creation":{"ephemeral_1h_input_tokens":777}}}}}`
	var metaEv CCStreamEvent
	if err := json.Unmarshal([]byte(rawMeta), &metaEv); err != nil {
		t.Fatalf("unmarshal provider-metadata: %v", err)
	}
	if _, err := n.Consume(metaEv); err != nil {
		t.Fatalf("consume provider-metadata: %v", err)
	}

	var toolCalls int
	var finishReason string
	for _, ev := range events {
		switch ev.kind {
		case normalizedToolCall:
			toolCalls++
			if ev.toolCall.ID != "cli-1" {
				t.Fatalf("unexpected tool call emitted: %+v", ev.toolCall)
			}
		case normalizedFinish:
			finishReason = ev.finishReason
		}
	}
	if toolCalls != 1 {
		t.Fatalf("toolCalls = %d, want 1", toolCalls)
	}
	if finishReason != "stop" {
		t.Fatalf("finishReason = %q, want stop for pause_turn", finishReason)
	}
	_, _, _, cw := n.FinalUsage()
	if cw != 777 {
		t.Fatalf("cacheWrite = %d, want 777", cw)
	}
}

func TestHandleNonStreamRecordsPartialUsageOnEarlyError(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"text-delta","text":"partial"}`,
		`data: {"type":"finish-step","usage":{"inputTokens":120,"outputTokens":35,"inputTokenDetails":{"cacheReadTokens":40,"cacheWriteTokens":15}}}`,
		`data: {"type":"error","error":{"message":"mid-stream boom"}}`,
		"",
	}, "\n\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
	usage := &UsageTracker{}
	rec := httptest.NewRecorder()
	handleNonStream(rec, resp, "test-model", usage, &Config{})

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if usage.TotalRequests.Load() != 1 || usage.PromptTokens.Load() != 120 ||
		usage.CompletionTokens.Load() != 35 || usage.CacheReadTokens.Load() != 40 ||
		usage.CacheWriteTokens.Load() != 15 {
		t.Fatalf("partial usage not recorded: req=%d prompt=%d comp=%d read=%d write=%d",
			usage.TotalRequests.Load(), usage.PromptTokens.Load(), usage.CompletionTokens.Load(),
			usage.CacheReadTokens.Load(), usage.CacheWriteTokens.Load())
	}
}

func TestNormalizeUpstreamErrorUpgradeRequired(t *testing.T) {
	// Nested error object with minVersion.
	nestedBody, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":       "upgrade_required",
			"message":    "CLI version too old",
			"minVersion": "1.97.0",
		},
	})
	gotNested := normalizeUpstreamError(http.StatusUpgradeRequired, nestedBody, http.Header{})
	if gotNested.Code != "upgrade_required" || gotNested.MinVersion != "1.97.0" || gotNested.Message != "CLI version too old" {
		t.Fatalf("nested = %+v", gotNested)
	}
	if !strings.Contains(gotNested.Error(), "min_version=1.97.0") {
		t.Fatalf("Error() = %q, want min_version=1.97.0", gotNested.Error())
	}

	// Top-level fields with minVersion.
	topBody, _ := json.Marshal(map[string]any{
		"code":       "upgrade_required",
		"message":    "Please update",
		"minVersion": " 1.98.0 ",
	})
	gotTop := normalizeUpstreamError(http.StatusForbidden, topBody, http.Header{})
	if gotTop.Code != "upgrade_required" || gotTop.MinVersion != "1.98.0" {
		t.Fatalf("top = %+v", gotTop)
	}

	// Bare HTTP 426 without explicit code defaults to upgrade_required.
	gotBare := normalizeUpstreamError(http.StatusUpgradeRequired, []byte("Upgrade Required"), http.Header{})
	if gotBare.Code != "upgrade_required" || gotBare.Type != "api_error" {
		t.Fatalf("bare 426 = %+v", gotBare)
	}
}

func TestShouldFailoverUpgradeRequired(t *testing.T) {
	for _, status := range []int{http.StatusUpgradeRequired, http.StatusForbidden, http.StatusBadRequest} {
		err := &upstreamAPIError{
			Status:     status,
			Code:       "upgrade_required",
			Message:    "upgrade",
			MinVersion: "1.97.0",
		}
		if shouldFailover(err) {
			t.Fatalf("shouldFailover(status=%d, upgrade_required) = true, want false", status)
		}
	}
	if shouldFailover(&upstreamAPIError{Status: http.StatusUpgradeRequired, Message: "upgrade"}) {
		t.Fatalf("shouldFailover(426) = true, want false")
	}
}

func TestCCClientSendUpgradeRequiredSkipsFailoverAndFailureRecording(t *testing.T) {
	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusUpgradeRequired)
		_, _ = w.Write([]byte(`{"error":{"code":"upgrade_required","message":"Please upgrade","minVersion":"1.97.0"}}`))
	}))
	defer srv.Close()

	pool := poolWithKeys("key-a", "key-b")
	client := NewCCClientWithPool(pool, srv.URL)

	_, _, err := client.Send(context.Background(), chatRequestForTest())
	var upErr *upstreamAPIError
	if !errors.As(err, &upErr) {
		t.Fatalf("err = %v, want *upstreamAPIError", err)
	}
	if upErr.Code != "upgrade_required" || upErr.MinVersion != "1.97.0" {
		t.Fatalf("upErr = %+v, want code=upgrade_required minVersion=1.97.0", upErr)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (no failover on upgrade_required)", attempts)
	}
	for _, k := range []string{"key-a", "key-b"} {
		acct := pool.Get(accountID(k))
		if acct.Errors.Load() != 0 || acct.View().LastError != "" {
			t.Fatalf("account %s recorded unexpected failure: errors=%d view=%+v", acct.Name, acct.Errors.Load(), acct.View())
		}
	}
}

func TestEffectiveMoatCreditsModesAndOverride(t *testing.T) {
	var seen []struct {
		key  string
		has  bool
		moat string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, has := r.Header["X-Cmd-Moat-Credits"]
		seen = append(seen, struct {
			key  string
			has  bool
			moat string
		}{
			key:  r.Header.Get("Authorization"),
			has:  has,
			moat: r.Header.Get("X-Cmd-Moat-Credits"),
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`))
	}))
	defer srv.Close()

	var cfg Config
	if got := cfg.MoatCreditsMode(); got != MoatCreditsPassthrough {
		t.Fatalf("default Config.MoatCreditsMode() = %q, want %q", got, MoatCreditsPassthrough)
	}
	cfg.SetMoatCreditsMode(MoatCreditsPassthrough)
	if cfg.CommandCode.MoatCredits != "" {
		t.Fatalf("passthrough default should clear YAML field, got %q", cfg.CommandCode.MoatCredits)
	}

	pool := NewAccountPool([]AccountConfig{{Name: "acct", APIKey: "cc-key"}})
	acct := pool.List()[0]
	client := NewCCClientWithPool(pool, srv.URL)
	if got := client.MoatCreditsMode(); got != MoatCreditsPassthrough {
		t.Fatalf("default CCClient.MoatCreditsMode() = %q, want %q", got, MoatCreditsPassthrough)
	}

	send := func(clientVal string) (bool, string) {
		seen = nil
		ctx := context.Background()
		if clientVal != "" {
			ctx = withCmdMoatCredits(ctx, clientVal)
		}
		resp, _, err := client.Send(ctx, chatRequestForTest())
		if err != nil {
			t.Fatalf("Send(%q) err = %v", clientVal, err)
		}
		resp.Body.Close()
		if len(seen) != 1 {
			t.Fatalf("seen len = %d, want 1", len(seen))
		}
		return seen[0].has, seen[0].moat
	}

	// Default passthrough forwards client header when truthy and omits otherwise.
	if has, _ := send(""); has {
		t.Fatal("passthrough without header should omit X-Cmd-Moat-Credits")
	}
	if has, val := send("true"); !has || val != "1" {
		t.Fatalf("passthrough true got has=%v val=%q, want true/1", has, val)
	}
	if has, _ := send("0"); has {
		t.Fatal("passthrough 0 should omit X-Cmd-Moat-Credits")
	}

	// Global on sends "1" even when client omits or sends "false".
	client.SetMoatCreditsMode(MoatCreditsOn)
	if has, val := send(""); !has || val != "1" {
		t.Fatalf("global on without header got has=%v val=%q, want true/1", has, val)
	}
	if has, val := send("false"); !has || val != "1" {
		t.Fatalf("global on with false got has=%v val=%q, want true/1", has, val)
	}

	// Per-account off overrides global on.
	acct.SetMoatCreditsMode(MoatCreditsOff)
	if has, _ := send("1"); has {
		t.Fatal("account off should override global on and omit X-Cmd-Moat-Credits")
	}

	// Global off omits even when client sends "1", while per-account on overrides it.
	acct.SetMoatCreditsMode(MoatCreditsInherit)
	client.SetMoatCreditsMode(MoatCreditsOff)
	if has, _ := send("1"); has {
		t.Fatal("global off should omit X-Cmd-Moat-Credits")
	}
	acct.SetMoatCreditsMode(MoatCreditsOn)
	if has, val := send(""); !has || val != "1" {
		t.Fatalf("account on should override global off, got has=%v val=%q", has, val)
	}
}
