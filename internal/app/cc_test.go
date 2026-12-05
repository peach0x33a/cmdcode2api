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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		gotPath = r.URL.Path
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
		"x-session-id":           ccSessionID,
		"User-Agent":             ccUserAgent,
		"Authorization":          "Bearer cc-key",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, got.Get(k), v)
		}
	}

	// The reported CLI version must track a real command-code release rather
	// than drifting arbitrarily; keep it parseable as a dotted version.
	if !strings.Contains(ccCLIVersion, ".") {
		t.Errorf("ccCLIVersion = %q, want a dotted version", ccCLIVersion)
	}
	if len(ccSessionID) != 36 || strings.Count(ccSessionID, "-") != 4 {
		t.Errorf("ccSessionID = %q, want UUID v4 format", ccSessionID)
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

	if got.Get("X-Cmd-Zdr") != "zdr-enabled" {
		t.Errorf("X-Cmd-Zdr = %q, want %q", got.Get("X-Cmd-Zdr"), "zdr-enabled")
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
		pool := NewAccountPool([]AccountConfig{
			{Name: "inherit", APIKey: "key-inherit", ZDR: ZDRInherit},
			{Name: "forced-off", APIKey: "key-off", ZDR: ZDROff},
			{Name: "forced-on", APIKey: "key-on", ZDR: ZDROn},
		})
		client := NewCCClientWithPool(pool, srv.URL)
		client.SetZDRMode(ZDROn)
		seen = nil
		failFirst = false

		ctx := withCmdZdr(context.Background(), "custom-zdr")
		for i := 0; i < 3; i++ {
			resp, _, err := client.Send(ctx, req)
			if err != nil {
				t.Fatalf("Send(%d): %v", i, err)
			}
			resp.Body.Close()
		}
		if len(seen) != 3 {
			t.Fatalf("seen = %d, want 3", len(seen))
		}
		if !seen[0].has || seen[0].zdr != "1" {
			t.Errorf("inherit with global on: %+v, want X-Cmd-Zdr=1", seen[0])
		}
		if seen[1].has {
			t.Errorf("forced-off with global on: %+v, want no X-Cmd-Zdr", seen[1])
		}
		if !seen[2].has || seen[2].zdr != "1" {
			t.Errorf("forced-on with global on: %+v, want X-Cmd-Zdr=1", seen[2])
		}
	})

	t.Run("global off ignores client header for inherit accounts", func(t *testing.T) {
		pool := NewAccountPool([]AccountConfig{
			{Name: "inherit", APIKey: "key-inherit", ZDR: ZDRInherit},
			{Name: "forced-on", APIKey: "key-on", ZDR: ZDROn},
			{Name: "forced-off", APIKey: "key-off", ZDR: ZDROff},
		})
		client := NewCCClientWithPool(pool, srv.URL)
		client.SetZDRMode(ZDROff)
		seen = nil
		failFirst = false

		ctx := withCmdZdr(context.Background(), "custom-zdr")
		for i := 0; i < 3; i++ {
			resp, _, err := client.Send(ctx, req)
			if err != nil {
				t.Fatalf("Send(%d): %v", i, err)
			}
			resp.Body.Close()
		}
		if len(seen) != 3 {
			t.Fatalf("seen = %d, want 3", len(seen))
		}
		if seen[0].has {
			t.Errorf("inherit with global off: %+v, want no X-Cmd-Zdr", seen[0])
		}
		if !seen[1].has || seen[1].zdr != "1" {
			t.Errorf("forced-on with global off: %+v, want X-Cmd-Zdr=1", seen[1])
		}
		if seen[2].has {
			t.Errorf("forced-off with global off: %+v, want no X-Cmd-Zdr", seen[2])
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
		if acct == nil || acct.Name != "second-inherit" {
			t.Fatalf("acct = %v, want second-inherit", acct)
		}
		if len(seen) != 2 {
			t.Fatalf("seen = %d, want 2", len(seen))
		}
		if seen[0].has {
			t.Errorf("attempt 0 (forced-off) got %+v, want no X-Cmd-Zdr", seen[0])
		}
		if !seen[1].has || seen[1].zdr != "custom-zdr" {
			t.Errorf("attempt 1 (inherit) got %+v, want X-Cmd-Zdr=custom-zdr", seen[1])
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
