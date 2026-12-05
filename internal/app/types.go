package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// ============================================================================
// OpenAI 兼容格式（客户端 ↔ 我们）
// ============================================================================

type ChatRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
	// MaxTokens is the deprecated OpenAI field. MaxCompletionTokens is its
	// replacement and is what current clients actually send, so both are read
	// and MaxCompletionTokens wins. Accepting only max_tokens silently dropped
	// the caller's budget and cut tool arguments off at the default.
	MaxTokens           int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens int            `json:"max_completion_tokens,omitempty"`
	Tools               []Tool          `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	N                   *int            `json:"n,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	// ReasoningEffort is the OpenAI thinking level. It is forwarded to
	// Command Code as params.reasoning_effort. Empty means the caller did not
	// choose a level, so the upstream model/provider default applies.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// PromptCacheKey is the optional OpenAI cache-routing key. When provided,
	// it pins the upstream x-session-id / threadId for sticky prompt caching.
	PromptCacheKey string `json:"prompt_cache_key,omitempty"`
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// OutputTokenBudget returns the caller's requested completion-token limit,
// or 0 when they did not ask for one.
func (r *ChatRequest) OutputTokenBudget() int {
	if r.MaxCompletionTokens > 0 {
		return r.MaxCompletionTokens
	}
	if r.MaxTokens > 0 {
		return r.MaxTokens
	}
	return 0
}

type Message struct {
	Role             string         `json:"role"`
	Content          MessageContent `json:"content"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall     `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	Name             string         `json:"name,omitempty"`
}

// MessageContent is the OpenAI message content union: string, content parts,
// or null. Keeping the variants explicit prevents conversion code from
// silently ignoring valid JSON shapes.
type MessageContent struct {
	text  *string
	parts []ContentPart
}

func TextContent(text string) MessageContent {
	return MessageContent{text: &text}
}

func PartsContent(parts ...ContentPart) MessageContent {
	return MessageContent{parts: append([]ContentPart(nil), parts...)}
}

func (c MessageContent) TextValue() (string, bool) {
	if c.text == nil {
		return "", false
	}
	return *c.text, true
}

func (c MessageContent) PartsValue() []ContentPart {
	return append([]ContentPart(nil), c.parts...)
}

func (c MessageContent) PlainText() string {
	if c.text != nil {
		return *c.text
	}
	var out strings.Builder
	for _, part := range c.parts {
		if part.Type == "text" {
			out.WriteString(part.Text)
		}
	}
	return out.String()
}

func (c MessageContent) IsEmpty() bool {
	return c.PlainText() == "" && len(c.parts) == 0
}

func (c *MessageContent) UnmarshalJSON(data []byte) error {
	*c = MessageContent{}
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		return nil
	}

	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		c.text = &text
		return nil
	}

	var parts []ContentPart
	if err := json.Unmarshal(data, &parts); err == nil {
		c.parts = parts
		return nil
	}

	return fmt.Errorf("message content must be a string, an array of content parts, or null")
}

func (c MessageContent) MarshalJSON() ([]byte, error) {
	if c.text != nil {
		return json.Marshal(*c.text)
	}
	if c.parts != nil {
		return json.Marshal(c.parts)
	}
	return []byte("null"), nil
}

type ContentPart struct {
	Type     string    `json:"type"` // "text" | "image_url"
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// rawContentPart is the wire shape of one content part as sent by clients. Its
// accessors normalize the image variants clients actually use.
type rawContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	ImageURL json.RawMessage `json:"image_url"`
	Source   json.RawMessage `json:"source"`
}

// UnmarshalJSON accepts every image shape common OpenAI-compatible clients
// emit and normalizes it to the canonical
// {"type":"image_url","image_url":{"url":...}} form so the conversion layer
// only ever sees one representation. It also accepts the Anthropic
// {"type":"image","source":{...}} block. Unknown types are kept verbatim so
// contentToCC can reject them with a precise message.
func (p *ContentPart) UnmarshalJSON(data []byte) error {
	var raw rawContentPart
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Type = raw.Type
	p.Text = raw.Text
	if raw.Type == "text" {
		return nil
	}

	switch raw.Type {
	case "image_url", "input_image":
		imageURL, detail, err := raw.imageURL()
		if err != nil {
			return err
		}
		p.Type = "image_url"
		p.ImageURL = &ImageURL{URL: imageURL, Detail: detail}
	case "image":
		// Anthropic-style block. Fall back to a plain image_url if a client
		// sends {"type":"image","image_url":...} instead of a source object.
		if imageURL, err := raw.anthropicSource(); err != nil {
			return err
		} else if imageURL != "" {
			p.Type = "image_url"
			p.ImageURL = &ImageURL{URL: imageURL}
			return nil
		}
		imageURL, detail, err := raw.imageURL()
		if err != nil {
			return err
		}
		p.Type = "image_url"
		p.ImageURL = &ImageURL{URL: imageURL, Detail: detail}
	}
	return nil
}

// imageURL accepts both the standard object form {"url":...,"detail":...} and
// the bare string form "data:...".
func (r rawContentPart) imageURL() (url, detail string, err error) {
	if len(r.ImageURL) == 0 || string(r.ImageURL) == "null" {
		return "", "", nil
	}
	var asString string
	if err := json.Unmarshal(r.ImageURL, &asString); err == nil {
		return asString, "", nil
	}
	var obj ImageURL
	if err := json.Unmarshal(r.ImageURL, &obj); err != nil {
		return "", "", fmt.Errorf("image_url must be a string or an object with a url")
	}
	return obj.URL, obj.Detail, nil
}

// anthropicSource converts {"type":"base64","media_type":...,"data":...} (or a
// url source) into a data URL the rest of the pipeline understands. It returns
// an empty string when no source is present.
func (r rawContentPart) anthropicSource() (string, error) {
	if len(r.Source) == 0 || string(r.Source) == "null" {
		return "", nil
	}
	var src struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(r.Source, &src); err != nil {
		return "", fmt.Errorf("image source must be an object")
	}
	if src.URL != "" {
		return src.URL, nil
	}
	if src.Data == "" {
		return "", nil
	}
	mediaType := src.MediaType
	if mediaType == "" {
		mediaType = "image/png"
	}
	return "data:" + mediaType + ";base64," + src.Data, nil
}

type Tool struct {
	Type     string       `json:"type"` // "function"
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type toolCallSource uint8

const (
	toolCallSourceUnknown toolCallSource = iota
	toolCallSourceAuthoritative
)

type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"` // "function"
	Function CallFunc `json:"function"`

	// Internal provenance supports stable authoritative-event deduplication.
	source toolCallSource
}

type CallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// 非流式响应
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage,omitempty"`
}

type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

type Usage struct {
	PromptTokens        int                  `json:"prompt_tokens"`
	CompletionTokens    int                  `json:"completion_tokens"`
	TotalTokens         int                  `json:"total_tokens"`
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

// PromptTokensDetails contains the standard OpenAI-compatible breakdown of
// prompt tokens. CachedTokens maps Command Code's cacheReadTokens field to
// prompt_tokens_details.cached_tokens.
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// 流式响应块
type ChatStreamChunk struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []StreamChoice `json:"choices"`
	Usage   *Usage         `json:"usage,omitempty"`
}

type StreamChoice struct {
	Index        int         `json:"index"`
	Delta        StreamDelta `json:"delta"`
	FinishReason *string     `json:"finish_reason"`
}

// StreamToolCall is the streaming delta variant of ToolCall.
// Unlike the non-streaming ToolCall (used in Message), it includes an
// index field required by the OpenAI streaming protocol so that AI SDK
// clients can associate delta chunks to the correct tool call position.
type StreamToolCall struct {
	Index    int       `json:"index"`
	ID       string    `json:"id,omitempty"`
	Type     string    `json:"type,omitempty"`
	Function *CallFunc `json:"function,omitempty"`
}

type StreamDelta struct {
	Role             string           `json:"role,omitempty"`
	Content          string           `json:"content,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ToolCalls        []StreamToolCall `json:"tool_calls,omitempty"`
}

// MODELS 列表
type ModelInfo struct {
	ID               string   `json:"id"`
	Object           string   `json:"object"`
	Created          int64    `json:"created"`
	OwnedBy          string   `json:"owned_by"`
	ContextWindow    int      `json:"context_window,omitempty"`
	Name             string   `json:"name,omitempty"`
	Aliases          []string `json:"aliases,omitempty"`
	Hidden           bool     `json:"hidden,omitempty"`
	MaxOutputTokens  int      `json:"max_output_tokens,omitempty"`
	InputModalities  []string `json:"input_modalities,omitempty"`
	ReasoningEfforts []string `json:"reasoning_efforts,omitempty"`
	ZDR              *bool    `json:"zdr,omitempty"`
	Category         string   `json:"category,omitempty"`
	MinimumPlan      *string  `json:"minimum_plan,omitempty"`
	MinimumPlanSet   bool     `json:"-"`
}

type ModelList struct {
	Object string      `json:"object"`
	Data   []ModelInfo `json:"data"`
}

// CCProviderModel CC API /provider/v1/models（含 ?view=client）返回的单个模型
type CCProviderModel struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Aliases          []string `json:"aliases,omitempty"`
	Hidden           bool     `json:"hidden,omitempty"`
	ContextLength    int      `json:"context_length"`
	MaxOutputTokens  int      `json:"maxOutputTokens,omitempty"`
	InputModalities  []string `json:"inputModalities,omitempty"`
	ReasoningEfforts []string `json:"reasoningEfforts,omitempty"`
	ZDR              *bool    `json:"zdr,omitempty"`
	Category         string   `json:"category,omitempty"`
	MinimumPlan      *string  `json:"minimumPlan,omitempty"`
	MinimumPlanSet   bool     `json:"-"`
}

// UnmarshalJSON decodes CCProviderModel while distinguishing omitted minimumPlan
// from an explicit JSON null (minimumPlan: null).
func (m *CCProviderModel) UnmarshalJSON(data []byte) error {
	type ccProviderModelAlias CCProviderModel
	var raw struct {
		ccProviderModelAlias
		ContextWindowAlt int             `json:"contextWindow"`
		ContextLengthAlt int             `json:"contextLength"`
		RawMinimumPlan   json.RawMessage `json:"minimumPlan"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*m = CCProviderModel(raw.ccProviderModelAlias)
	if m.ContextLength == 0 {
		if raw.ContextLengthAlt > 0 {
			m.ContextLength = raw.ContextLengthAlt
		} else if raw.ContextWindowAlt > 0 {
			m.ContextLength = raw.ContextWindowAlt
		}
	}
	if len(raw.RawMinimumPlan) > 0 {
		m.MinimumPlanSet = true
		var plan *string
		if err := json.Unmarshal(raw.RawMinimumPlan, &plan); err != nil {
			return err
		}
		m.MinimumPlan = plan
	} else {
		m.MinimumPlanSet = false
		m.MinimumPlan = nil
	}
	return nil
}

// CCProviderModelList CC API /provider/v1/models 响应（支持旧版 data 与 ?view=client 的 models 格式）
type CCProviderModelList struct {
	Object              string            `json:"object,omitempty"`
	Data                []CCProviderModel `json:"data,omitempty"`
	CatalogVersion      string            `json:"catalogVersion,omitempty"`
	RefreshAfterSeconds int               `json:"refreshAfterSeconds,omitempty"`
	Models              []CCProviderModel `json:"models,omitempty"`
}

// Items returns the model slice from either ?view=client (models) or legacy (data).
func (l CCProviderModelList) Items() []CCProviderModel {
	if l.Models != nil {
		return l.Models
	}
	return l.Data
}

// ============================================================================
// Command Code 内部格式（我们 ↔ CC 服务器）
// ============================================================================

type CCRequest struct {
	Config         CCConfig `json:"config"`
	Memory         any      `json:"memory"`
	Taste          any      `json:"taste"`
	Skills         any      `json:"skills"`
	PermissionMode string   `json:"permissionMode"`
	ThreadID       string   `json:"threadId,omitempty"`
	Params         CCParams `json:"params"`
}

type CCConfig struct {
	WorkingDir    string   `json:"workingDir"`
	Date          string   `json:"date"`
	Environment   string   `json:"environment"`
	Structure     []string `json:"structure"`
	IsGitRepo     bool     `json:"isGitRepo"`
	CurrentBranch string   `json:"currentBranch"`
	MainBranch    string   `json:"mainBranch"`
	GitStatus     string   `json:"gitStatus"`
	RecentCommits []any    `json:"recentCommits"`
}

type CCParams struct {
	Model           string   `json:"model"`
	Messages        []CCMsg  `json:"messages"`
	Tools           []CCTool `json:"tools"`
	System          string   `json:"system,omitempty"`
	MaxTokens       int      `json:"max_tokens"`
	Stream          bool     `json:"stream"`
	Temperature     *float64 `json:"temperature,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort,omitempty"`
}

type CCMsg struct {
	Role    string   `json:"role"`
	Content []CCPart `json:"content"`
}

type CCPart struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	Image      string          `json:"image,omitempty"`
	MimeType   string          `json:"mimeType,omitempty"`
	ToolCallID string          `json:"toolCallId,omitempty"`
	ToolName   string          `json:"toolName,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	Output     *CCOutput       `json:"output,omitempty"`
}

type CCOutput struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type CCTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
}

// CC SSE 事件
type CCStreamEvent struct {
	Type            string   `json:"type"`
	ID              string   `json:"id,omitempty"`
	MessageID       string   `json:"messageId,omitempty"`
	Text            string   `json:"text,omitempty"`
	Delta           string   `json:"delta,omitempty"`
	ToolCallID      string   `json:"toolCallId,omitempty"`
	ToolName        string   `json:"toolName,omitempty"`
	Input           any      `json:"input,omitempty"`
	Args            any      `json:"args,omitempty"`
	Arguments       any      `json:"arguments,omitempty"`
	FinishReason    string   `json:"finishReason,omitempty"`
	RawFinishReason string   `json:"rawFinishReason,omitempty"`
	Usage            *CCUsage       `json:"usage,omitempty"`
	TotalUsage       *CCUsage       `json:"totalUsage,omitempty"`
	CacheWriteTokens int            `json:"cacheWriteTokens,omitempty"`
	ProviderExecuted bool           `json:"providerExecuted,omitempty"`
	ProviderMetadata map[string]any `json:"providerMetadata,omitempty"`
	Error            any            `json:"error,omitempty"`

	// Presence is tracked separately because omitted and explicit null both
	// decode to nil, but neither may be fabricated into executable {} input.
	inputPresent     bool
	argsPresent      bool
	argumentsPresent bool
}

func (e *CCStreamEvent) UnmarshalJSON(data []byte) error {
	type wireEvent CCStreamEvent
	var decoded wireEvent
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*e = CCStreamEvent(decoded)
	_, e.inputPresent = fields["input"]
	_, e.argsPresent = fields["args"]
	_, e.argumentsPresent = fields["arguments"]
	return nil
}

type CCUsage struct {
	InputTokens       int             `json:"inputTokens"`
	OutputTokens      int             `json:"outputTokens"`
	TotalTokens       int             `json:"totalTokens"`
	ReasoningTokens   int             `json:"reasoningTokens"`
	InputTokenDetails *CCTokenDetails `json:"inputTokenDetails,omitempty"`
}

type CCTokenDetails struct {
	CacheReadTokens  int `json:"cacheReadTokens"`
	CacheWriteTokens int `json:"cacheWriteTokens"`
}
