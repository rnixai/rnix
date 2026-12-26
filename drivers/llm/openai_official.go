package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"

	"github.com/rnixai/rnix/internal/jsonnum"
)

var (
	_ LLMDriver         = (*OpenAIDriver)(nil)
	_ ToolCallingDriver = (*OpenAIDriver)(nil)
	_ HealthChecker     = (*OpenAIDriver)(nil)
)

// OpenAIDriver implements LLMDriver and ToolCallingDriver using the official
// openai-go SDK (github.com/openai/openai-go/v3).
type OpenAIDriver struct {
	client           openai.Client
	name             string
	defaultModel     string
	defaultTimeout   time.Duration
	streamUsage      bool
	defaultMaxTokens int
	reasoningEffort  string
	maxTokensField   string
	missingKey       missingKeyEnv
}

// OpenAIOption configures an OpenAIDriver.
type OpenAIOption func(*openaiDriverConfig)

type openaiDriverConfig struct {
	model           string
	timeout         time.Duration
	sdkOpts         []option.RequestOption
	streamUsage     bool
	maxTokens       int
	reasoningEffort string
	maxTokensField  string
	// reasoningSummary is used by the Responses driver only (Story 79.5a).
	reasoningSummary string
	baseURL          string
	missingKey       missingKeyEnv
}

func WithOpenAIModel(model string) OpenAIOption {
	return func(c *openaiDriverConfig) { c.model = model }
}

func WithOpenAITimeout(timeout time.Duration) OpenAIOption {
	return func(c *openaiDriverConfig) { c.timeout = timeout }
}

// WithOpenAIBaseURL overrides the default OpenAI API base URL.
func WithOpenAIBaseURL(baseURL string) OpenAIOption {
	return func(c *openaiDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, option.WithBaseURL(baseURL))
		c.baseURL = baseURL
	}
}

// WithOpenAIMissingKeyEnv marks the driver as configured with an api_key_env
// that is not set: requests fail with ErrAuth instead of being sent.
func WithOpenAIMissingKeyEnv(env string) OpenAIOption {
	return func(c *openaiDriverConfig) { c.missingKey = missingKeyEnv(env) }
}

// WithOpenAIKey sets the API key for the OpenAI client.
func WithOpenAIKey(key string) OpenAIOption {
	return func(c *openaiDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, option.WithAPIKey(key))
	}
}

// WithOpenAIHTTPClient sets a custom HTTP client (useful for testing).
func WithOpenAIHTTPClient(client option.HTTPClient) OpenAIOption {
	return func(c *openaiDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, option.WithHTTPClient(client))
	}
}

// WithOpenAIStreamUsage enables stream_options.include_usage in stream requests.
func WithOpenAIStreamUsage(enabled bool) OpenAIOption {
	return func(c *openaiDriverConfig) { c.streamUsage = enabled }
}

// WithOpenAIMaxTokensField selects the wire field for the output-token cap:
// "max_completion_tokens" writes MaxCompletionTokens; anything else (default)
// keeps the legacy max_tokens that compatible endpoints (DeepSeek, ...)
// document. Story 79.4.
func WithOpenAIMaxTokensField(field string) OpenAIOption {
	return func(c *openaiDriverConfig) { c.maxTokensField = field }
}

// WithOpenAIMaxTokens sets the default max output tokens for requests that don't specify one.
func WithOpenAIMaxTokens(n int) OpenAIOption {
	return func(c *openaiDriverConfig) { c.maxTokens = n }
}

// WithOpenAIReasoningEffort sets the reasoning_effort sent on every request.
// The value is passed through verbatim — shared.ReasoningEffort is an open
// string type with no runtime validation, so "xhigh" (gpt-5.1-codex-max+) and
// any future vendor level work without a code change. Empty = unset.
func WithOpenAIReasoningEffort(effort string) OpenAIOption {
	return func(c *openaiDriverConfig) { c.reasoningEffort = effort }
}

// WithOpenAISDKOption appends a raw SDK request option.
func WithOpenAISDKOption(opt option.RequestOption) OpenAIOption {
	return func(c *openaiDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, opt)
	}
}

// NewOpenAIDriver creates a new driver backed by the official openai-go SDK.
// By default the SDK reads OPENAI_API_KEY and OPENAI_BASE_URL from the env.
func NewOpenAIDriver(name string, opts ...OpenAIOption) *OpenAIDriver {
	cfg := openaiDriverConfig{
		timeout:     DefaultTimeout,
		streamUsage: true,
	}
	for _, o := range opts {
		o(&cfg)
	}
	client := newOpenAISDKClient(cfg.sdkOpts, cfg.baseURL)
	return &OpenAIDriver{
		client:           client,
		name:             name,
		defaultModel:     cfg.model,
		defaultTimeout:   cfg.timeout,
		streamUsage:      cfg.streamUsage,
		defaultMaxTokens: cfg.maxTokens,
		reasoningEffort:  cfg.reasoningEffort,
		maxTokensField:   cfg.maxTokensField,
		missingKey:       cfg.missingKey,
	}
}

// newOpenAISDKClient builds the openai-go client shared by the Chat
// Completions driver and the Responses driver (Story 79.5a), with the
// middleware stack in its contractual order. With a third-party baseURL the
// SDK's environment defaults are left out (see thirdPartyBaseURL).
func newOpenAISDKClient(userOpts []option.RequestOption, baseURL string) openai.Client {
	sdkOpts := append([]option.RequestOption(nil), userOpts...)
	// 56.2 raw capture: 把捕获 middleware 追加到 sdkOpts。option.Middleware
	// 是 type alias 到同款 func 签名（drivers/llm/raw_capture.go 共享函数），
	// 在 SDK 默认 HTTP client 之上做 tee；不覆盖 WithOpenAIHTTPClient 测试
	// 注入（middleware 与 client 注入正交）。
	sdkOpts = append(sdkOpts, option.WithMiddleware(captureMiddlewareFunc), option.WithMiddleware(idleActivityMiddleware))
	// Story 79.4: both middlewares are prepended so they sit OUTSIDE the
	// raw-capture middleware (first registered = outermost) — raw.jsonl keeps
	// the provider's original bytes and headers.
	//   - noSDKRetryOnRateLimit: 429/503/529 go straight to the kernel's
	//     Epic 73 chain (D1); 5xx/transport keep the SDK's backoff retries.
	//   - openaiErrorBodyShim: keeps the status on non-object "error" bodies.
	sdkOpts = append([]option.RequestOption{
		option.WithMiddleware(noSDKRetryOnRateLimit),
		option.WithMiddleware(openaiErrorBodyShim),
	}, sdkOpts...)
	if thirdPartyBaseURL(baseURL, "api.openai.com") {
		// openai-go has no public switch for its environment defaults; only
		// NewClient reads them, so build the services the drivers use directly.
		return openai.Client{
			Options:   sdkOpts,
			Chat:      openai.NewChatService(sdkOpts...),
			Models:    openai.NewModelService(sdkOpts...),
			Responses: responses.NewResponseService(sdkOpts...),
		}
	}
	return openai.NewClient(sdkOpts...)
}

func (d *OpenAIDriver) Info() DriverInfo {
	return DriverInfo{
		Name:            d.name,
		Provider:        d.name,
		DefaultModel:    d.defaultModel,
		DriverType:      DriverOpenAI,
		ReasoningEffort: d.reasoningEffort,
	}
}

// HealthCheck performs a lightweight GET /models check.
func (d *OpenAIDriver) HealthCheck(ctx context.Context) error {
	if err := d.missingKey.err(d.name); err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	_, err := d.client.Models.List(ctx)
	if err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	return nil
}

// --- Message / param conversion ---

func (d *OpenAIDriver) buildSDKMessages(req LLMRequest) []openai.ChatCompletionMessageParamUnion {
	var msgs []openai.ChatCompletionMessageParamUnion

	if len(req.Messages) > 0 {
		for _, m := range req.Messages {
			msg := convertMessageToSDK(m)
			if m.Role == "assistant" && m.Reasoning != "" && msg.OfAssistant != nil {
				// Story 75.1 AC3: round-trip reasoning in both spellings —
				// reasoning_content (DeepSeek) and reasoning (OpenRouter/GLM);
				// endpoints ignore the one they do not know. Set on the message
				// itself: option.WithJSONSet re-parses the whole body per field.
				msg.OfAssistant.SetExtraFields(map[string]any{
					"reasoning_content": m.Reasoning,
					"reasoning":         m.Reasoning,
				})
			}
			msgs = append(msgs, msg)
		}
	} else if req.Intent != "" {
		msgs = append(msgs, openai.UserMessage(req.Intent))
	}

	if req.SystemPrompt != "" && (len(msgs) == 0 || msgs[0].OfSystem == nil) {
		msgs = append([]openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(req.SystemPrompt),
		}, msgs...)
	}

	return msgs
}

func convertMessageToSDK(m Message) openai.ChatCompletionMessageParamUnion {
	switch m.Role {
	case "system":
		return openai.SystemMessage(m.Content)
	case "user":
		return openai.UserMessage(m.Content)
	case "assistant":
		if len(m.ToolCalls) > 0 {
			return buildAssistantToolCallMsg(m)
		}
		return openai.AssistantMessage(m.Content)
	case "tool":
		return openai.ToolMessage(m.Content, m.ToolCallID)
	default:
		return openai.UserMessage(m.Content)
	}
}

func buildAssistantToolCallMsg(m Message) openai.ChatCompletionMessageParamUnion {
	var asst openai.ChatCompletionAssistantMessageParam
	if m.Content != "" {
		asst.Content.OfString = openai.String(m.Content)
	}
	for _, tc := range m.ToolCalls {
		asst.ToolCalls = append(asst.ToolCalls, openai.ChatCompletionMessageToolCallUnionParam{
			OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
				ID: tc.ID,
				Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
					Name: tc.Name,
					// "{}" for a call without arguments: "null" is not an object
					// and strict endpoints (Qwen) answer 400.
					Arguments: responsesArguments(tc),
				},
			},
		})
	}
	return openai.ChatCompletionMessageParamUnion{OfAssistant: &asst}
}

func convertToolDefsToSDK(tools []ToolDef) []openai.ChatCompletionToolUnionParam {
	if len(tools) == 0 {
		return nil
	}
	result := make([]openai.ChatCompletionToolUnionParam, len(tools))
	for i, td := range tools {
		fdp := shared.FunctionDefinitionParam{
			Name:       td.Name,
			Parameters: shared.FunctionParameters(td.Parameters),
		}
		if td.Description != "" {
			fdp.Description = openai.String(td.Description)
		}
		result[i] = openai.ChatCompletionFunctionTool(fdp)
	}
	return result
}

// resolveEffort returns the per-request reasoning effort override, or the
// driver instance default (d.reasoningEffort) when the request leaves it empty.
// Value is passed through verbatim (no validation/mapping).
func (d *OpenAIDriver) resolveEffort(req LLMRequest) string {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return d.reasoningEffort
}

func (d *OpenAIDriver) buildParams(req LLMRequest, tools []ToolDef) openai.ChatCompletionNewParams {
	model := req.Model
	if model == "" {
		model = d.defaultModel
	}

	msgs := d.buildSDKMessages(req)
	params := openai.ChatCompletionNewParams{
		Messages: msgs,
		Model:    shared.ChatModel(model),
	}
	if req.Temperature != nil {
		params.Temperature = openai.Float(*req.Temperature)
	}
	maxTok := d.defaultMaxTokens
	if req.MaxTokens > 0 {
		maxTok = req.MaxTokens
	}
	if maxTok > 0 {
		if d.maxTokensField == "max_completion_tokens" {
			params.MaxCompletionTokens = openai.Int(int64(maxTok))
		} else {
			params.MaxTokens = openai.Int(int64(maxTok))
		}
	}
	// Passthrough: reasoning_effort sent verbatim when configured. shared.ReasoningEffort
	// is an open string type (none/minimal/low/medium/high/xhigh predefined, no validation),
	// so unknown/future levels pass through untouched. Empty = field omitted (omitzero).
	if effort := d.resolveEffort(req); effort != "" {
		params.ReasoningEffort = shared.ReasoningEffort(effort)
	}
	if sdkTools := convertToolDefsToSDK(tools); len(sdkTools) > 0 {
		params.Tools = sdkTools
	}
	return params
}

// --- Call / CallWithTools ---

func (d *OpenAIDriver) callInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	completion, err := d.client.Chat.Completions.New(ctx, d.buildParams(req, tools))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, NewLLMError(d.name, 0, ErrTimeout)
		}
		return nil, d.classifyError(err)
	}
	return d.convertCompletion(completion), nil
}

func (d *OpenAIDriver) Call(ctx context.Context, req LLMRequest) (*LLMResponse, error) {
	return d.callInternal(ctx, req, nil)
}

func (d *OpenAIDriver) CallWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	return d.callInternal(ctx, req, tools)
}

func (d *OpenAIDriver) convertCompletion(c *openai.ChatCompletion) *LLMResponse {
	resp := &LLMResponse{
		TokensUsed:        int(c.Usage.TotalTokens),
		InputTokens:       int(c.Usage.PromptTokens),
		OutputTokens:      int(c.Usage.CompletionTokens),
		CachedInputTokens: int(c.Usage.PromptTokensDetails.CachedTokens),
		ReasoningTokens:   int(c.Usage.CompletionTokensDetails.ReasoningTokens), // Story 79.6
	}
	if len(c.Choices) > 0 {
		// Story 79.2: provider value verbatim (OpenAI stop/length/tool_calls/
		// content_filter; DeepSeek adds insufficient_system_resource/aborted).
		resp.StopReason = c.Choices[0].FinishReason
		msg := c.Choices[0].Message
		resp.Content = msg.Content
		resp.ToolCalls = convertSDKToolCalls(msg.ToolCalls)

		// Extract reasoning with dual-spelling compatibility. Fallback order matches
		// openai_compat.reasoningText() for consistency: reasoning → reasoning_content.
		// Story 75.1 AC1: must use Raw() + json.Unmarshal, NOT Valid() (Valid() returns false for ExtraFields)
		if raw := msg.JSON.ExtraFields["reasoning"].Raw(); raw != "" {
			var reasoning string
			if err := json.Unmarshal([]byte(raw), &reasoning); err == nil && reasoning != "" {
				resp.Reasoning = reasoning
			}
		}
		if resp.Reasoning == "" {
			if raw := msg.JSON.ExtraFields["reasoning_content"].Raw(); raw != "" {
				var reasoning string
				if err := json.Unmarshal([]byte(raw), &reasoning); err == nil && reasoning != "" {
					resp.Reasoning = reasoning
				}
			}
		}

		// DeepSeek V4 特性：仅 reasoning 无 content 时，回填 content。
		// 带工具调用的轮次 content 本来就空，不回填——否则回传时推理会以
		// 正文身份与 reasoning_content 重复出现（审计 X3，真实 API 已证实）。
		if resp.Content == "" && resp.Reasoning != "" && len(resp.ToolCalls) == 0 {
			resp.Content = resp.Reasoning
		}
	}
	return resp
}

func convertSDKToolCalls(sdkCalls []openai.ChatCompletionMessageToolCallUnion) []ToolCall {
	if len(sdkCalls) == 0 {
		return nil
	}
	result := make([]ToolCall, len(sdkCalls))
	for i, tc := range sdkCalls {
		result[i] = ToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
		}
		if tc.Function.Arguments != "" {
			input, err := jsonnum.Object([]byte(tc.Function.Arguments))
			if err != nil {
				result[i].ParseError = fmt.Sprintf("invalid arguments JSON: %v; raw: %.200s", err, tc.Function.Arguments)
			} else {
				result[i].Input = input
			}
		}
	}
	return result
}

// --- Stream / StreamWithTools ---

func (d *OpenAIDriver) streamInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	// Timeout applies as an idle timeout on the SSE stream (see streamtimeout.go).
	parent := ctx
	ctx, idle, cancel := NewIdleTimer(parent, timeout)

	params := d.buildParams(req, tools)
	if d.streamUsage {
		params.StreamOptions = openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: openai.Bool(true),
		}
	}

	stream := d.client.Chat.Completions.NewStreaming(ctx, params).WithEventsMode()

	ch := make(chan StreamEvent, streamChanBuffer)

	go func() {
		defer close(ch)
		defer cancel()
		defer stream.Close()

		acc := openai.ChatCompletionAccumulator{}

		streamID := ""
		for stream.Next() {
			idle.Reset()
			chunk := stream.Current()
			if err := openaiInBandError(chunk.RawJSON()); err != nil {
				sendFinal(parent, ch, StreamEvent{Type: "error", Err: d.classifyError(err)})
				return
			}
			// Some compatible endpoints give every chunk its own id. The
			// accumulator rejects those, which would lose tool calls.
			if streamID == "" {
				streamID = chunk.ID
			}
			chunk.ID = streamID
			if !acc.AddChunk(chunk) && len(chunk.Choices) > 0 && len(chunk.Choices[0].Delta.ToolCalls) > 0 {
				sendFinal(parent, ch, StreamEvent{Type: "error", Err: NewLLMError(d.name, 0, fmt.Errorf("invalid tool call chunk: %w", ErrStreamFailed))})
				return
			}

			if len(chunk.Choices) > 0 {
				delta := chunk.Choices[0].Delta
				if delta.Content != "" {
					select {
					case ch <- StreamEvent{Type: "content", Content: delta.Content}:
					case <-ctx.Done():
						return
					}
				}

				// Story 75.1 AC2: Extract reasoning delta with dual-spelling compatibility.
				// Fallback order matches openai_compat.reasoningText(): reasoning → reasoning_content.
				// Must use Raw() + json.Unmarshal, NOT Valid() (Valid() returns false for ExtraFields)
				reasoningDelta := ""
				if raw := delta.JSON.ExtraFields["reasoning"].Raw(); raw != "" {
					var s string
					if err := json.Unmarshal([]byte(raw), &s); err == nil {
						reasoningDelta = s
					}
				}
				if reasoningDelta == "" {
					if raw := delta.JSON.ExtraFields["reasoning_content"].Raw(); raw != "" {
						var s string
						if err := json.Unmarshal([]byte(raw), &s); err == nil {
							reasoningDelta = s
						}
					}
				}
				if reasoningDelta != "" {
					select {
					case ch <- StreamEvent{Type: "reasoning", Content: reasoningDelta}:
					case <-ctx.Done():
						return
					}
				}
			}
		}

		if err := stream.Err(); err != nil {
			sendFinal(parent, ch, StreamEvent{Type: "error", Err: streamEndError(ctx, d.name, err, d.classifyError)})
			return
		}
		if len(acc.Choices) == 0 || acc.Choices[0].FinishReason == "" {
			sendFinal(parent, ch, StreamEvent{Type: "error", Err: errNoStopReason(d.name)})
			return
		}

		evt := StreamEvent{Type: "done"}
		if acc.Usage.TotalTokens > 0 {
			evt.TokensUsed = int(acc.Usage.TotalTokens)
			evt.InputTokens = int(acc.Usage.PromptTokens)
			evt.OutputTokens = int(acc.Usage.CompletionTokens)
			evt.CachedInputTokens = int(acc.Usage.PromptTokensDetails.CachedTokens)
			evt.ReasoningTokens = int(acc.Usage.CompletionTokensDetails.ReasoningTokens) // Story 79.6
		}
		if len(acc.Choices) > 0 {
			evt.ToolCalls = convertSDKToolCalls(acc.Choices[0].Message.ToolCalls)
			evt.StopReason = acc.Choices[0].FinishReason // Story 79.2, verbatim
		}
		sendFinal(parent, ch, evt)
	}()

	return ch, nil
}

func (d *OpenAIDriver) Stream(ctx context.Context, req LLMRequest) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, nil)
}

func (d *OpenAIDriver) StreamWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, tools)
}

// --- Error classification ---

// classifyError maps errors from the openai-go SDK into rnix LLMError types.
// The SDK's internal apierror.Error has a StatusCode field we extract via reflection.
// maxErrorBodyEvidence caps how much of an error response body is carried
// into the error text (an nginx HTML 502 page can be large).
const maxErrorBodyEvidence = 4096

// openaiErrorBodyText returns the (re-readable) error response body as
// evidence text, restoring it for any later reader. The SDK re-populates
// res.Body with a bytes buffer after reading it, so this is safe.
func openaiErrorBodyText(res *http.Response) string {
	if res == nil || res.Body == nil {
		return ""
	}
	b, _ := io.ReadAll(res.Body)
	res.Body = io.NopCloser(bytes.NewReader(b))
	if len(b) > maxErrorBodyEvidence {
		b = b[:maxErrorBodyEvidence]
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(b), ""))
}

// openaiErrorBodyShim keeps the HTTP status on error responses whose
// top-level "error" is not an object. openai-go v3.111's apierror.Error
// UnmarshalJSON rejects `{"error":"unauthorized"}` (string / number / array),
// and the SDK then returns the bare json error — the status code is lost and
// a 401/429 classifies as a generic failure (v3.29 tolerated it). Proxies and
// compatible endpoints do send this shape. The value is wrapped as
// {"message": <original>} so the provider's words survive; any other body
// (HTML, plain text, empty, object "error") passes through untouched.
// Story 79.4.
func openaiErrorBodyShim(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if err != nil || res == nil || res.StatusCode < 400 || res.Body == nil {
		return res, err
	}
	b, readErr := io.ReadAll(res.Body)
	_ = res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(b))
	if readErr != nil {
		return res, nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil {
		return res, nil
	}
	raw, ok := top["error"]
	if !ok {
		return res, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '{' || bytes.Equal(trimmed, []byte("null")) {
		return res, nil
	}
	var msg string
	if json.Unmarshal(trimmed, &msg) != nil {
		msg = string(trimmed) // number / array: keep the literal text
	}
	wrapped, _ := json.Marshal(map[string]string{"message": msg})
	top["error"] = wrapped
	nb, mErr := json.Marshal(top)
	if mErr != nil {
		return res, nil
	}
	res.Body = io.NopCloser(bytes.NewReader(nb))
	res.ContentLength = int64(len(nb))
	return res, nil
}

func (d *OpenAIDriver) classifyError(err error) error {
	if se, ok := errors.AsType[*ssestream.StreamError](err); ok {
		return classifyOpenAIStreamError(d.name, se)
	}
	return classifyOpenAISDKError(d.name, err)
}

// classifyOpenAISDKError maps an openai-go HTTP-level error into rnix
// LLMError types. Shared by the Chat Completions and Responses drivers
// (Story 79.5a): both surface the same apierror.Error.
func classifyOpenAISDKError(name string, err error) error {
	statusCode := extractSDKStatusCode(err)

	if statusCode > 0 {
		// Story 73.2 / AC2 + D1: openai.Error is an exported ALIAS of
		// apierror.Error (v3/aliases.go:17), so Response.Header is a direct
		// typed read. The reflection path above (extractSDKStatusCode) stays
		// — it works for ANY struct carrying a StatusCode field, a strictly
		// broader fallback than the type assertion (D1: do not delete it).
		// The SDK's own Error() dereferences Request AND Response, so msg is
		// taken ONLY inside the nil guard (a nil Response panic would turn a
		// recoverable throttle into a daemon-wide crash — reasonStep has no
		// recover). hdr needs only Response; msg needs BOTH. Non-SDK error
		// shapes keep the plain err.Error() text.
		// Review 2026-08-03: the guard used to run AFTER msg := err.Error(),
		// which made it dead code for the very shape it defends against.
		var hdr http.Header
		var msg, errType, errCode string
		if oaiErr, ok := errors.AsType[*openai.Error](err); ok {
			if oaiErr.Response != nil {
				hdr = oaiErr.Response.Header
			}
			if oaiErr.Response != nil && oaiErr.Request != nil {
				msg = err.Error()
			} else {
				msg = fmt.Sprintf("status %d", statusCode)
			}
			// Story 79.4 AC3: since openai-go v3.67 Error() is only
			// "OpenAI API error: 429 Too Many Requests" — the body is gone.
			// Re-attach the provider's own words (message + raw JSON) so
			// quota evidence and exit_reason provenance survive (73.1 AC2),
			// and lift the structured type/code for classification.
			if body := openaiErrorBodyText(oaiErr.Response); body != "" {
				msg += " " + body
			} else if oaiErr.Message != "" {
				msg += " " + oaiErr.Message
			}
			errType, errCode = oaiErr.Type, oaiErr.Code
		} else {
			msg = err.Error()
		}
		retryAfter, resetAt, source, _ := resolveRateLimitWait(hdr, msg, time.Now())
		switch statusCode {
		case 401:
			return NewLLMError(name, 401, fmt.Errorf("%s: %w", msg, ErrAuth))
		case 403:
			return NewLLMError(name, 403, fmt.Errorf("%s: %w", msg, ErrAuth))
		case 413:
			return NewLLMError(name, 413, fmt.Errorf("%s: %w", msg, ErrContextLength))
		case 429:
			// Story 73.1 / AC4: body-evidence split (no structured error.type
			// reachable through the SDK's reflected error shape).
			return NewLLMError(name, 429, NewRateLimitErrorWithWait(classifyRateLimitBody(msg, errType+" "+errCode), msg, retryAfter, resetAt, source))
		case 529, 503:
			// Story 73.1 / AC3.
			return NewLLMError(name, statusCode, NewRateLimitErrorWithWait(KindOverload, msg, retryAfter, resetAt, source))
		case 402:
			// DeepSeek "Insufficient Balance" (api-docs.deepseek.com/quick_start/error_codes),
			// served on both its OpenAI-format and /anthropic endpoints. Terminal:
			// retrying cannot top up the account, so it joins the quota class
			// (73.3 suspension) instead of falling through as a generic error.
			return NewLLMError(name, 402, NewRateLimitErrorWithWait(KindQuota, msg, retryAfter, resetAt, source))
		case 404:
			return NewLLMError(name, 404, fmt.Errorf("%s: %w", msg, ErrModelNotFound))
		case 400:
			// Story 79.4 AC3: structured code first (OpenAI), then the
			// message text for compatible endpoints that only say it in prose.
			if errCode == "context_length_exceeded" || isContextLengthMessage(msg) {
				return NewLLMError(name, 400, fmt.Errorf("%s: %w", msg, ErrContextLength))
			}
		}
		return NewLLMError(name, statusCode, fmt.Errorf("%s", msg))
	}

	return fmt.Errorf("openai [%s]: %w", name, err)
}

// openaiInBandError returns the error object of a stream event, or nil. The
// streams run in events mode because the SDK's own check also fires on
// "error": null, which some endpoints put in every chunk.
func openaiInBandError(raw string) error {
	if !strings.Contains(raw, `"error"`) {
		return nil
	}
	var top struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &top) != nil || len(top.Error) == 0 || string(top.Error) == "null" {
		return nil
	}
	return &ssestream.StreamError{
		Message: "received error while streaming: " + string(top.Error),
		Event:   ssestream.Event{Data: []byte(raw)},
	}
}

// classifyOpenAIStreamError maps an error object sent inside an HTTP 200 stream
// ({"error":{"message","type","code"}}). There is no HTTP status to go by, so
// the structured code / type decides, shared with the Responses driver; numeric
// codes (OpenRouter and other proxies) are the upstream HTTP status. Unknown
// shapes stay plain errors and keep the kernel's text-based retry rule.
func classifyOpenAIStreamError(name string, se *ssestream.StreamError) error {
	var top struct {
		Error struct {
			Message string          `json:"message"`
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
		} `json:"error"`
	}
	msg := se.Message
	if json.Unmarshal(se.Event.Data, &top) == nil && top.Error.Message != "" {
		msg = top.Error.Message
	}
	code := strings.Trim(string(top.Error.Code), `"`)
	if code == "null" {
		code = ""
	}
	detail := msg
	if id := cmp.Or(code, top.Error.Type); id != "" {
		detail = fmt.Sprintf("%s (code=%s)", msg, id)
	}
	switch code {
	case "401":
		return NewLLMError(name, 401, fmt.Errorf("%s: %w", detail, ErrAuth))
	case "403":
		return NewLLMError(name, 403, fmt.Errorf("%s: %w", detail, ErrAuth))
	case "413":
		return NewLLMError(name, 413, fmt.Errorf("%s: %w", detail, ErrContextLength))
	case "402":
		return NewLLMError(name, 402, NewRateLimitError(KindQuota, detail))
	case "429":
		return NewLLMError(name, 429, NewRateLimitError(classifyRateLimitBody(msg, top.Error.Type), detail))
	case "500", "502", "503", "504", "529":
		return NewLLMError(name, 503, NewRateLimitError(KindOverload, detail))
	}
	for _, id := range []string{code, top.Error.Type} {
		switch id {
		case "":
			continue
		case "rate_limit_error", "tokens", "requests":
			id = "rate_limit_exceeded"
		case "overloaded_error", "service_unavailable":
			id = "server_is_overloaded"
		}
		if err := responsesStreamFailure(name, id, msg); !errors.Is(err, ErrStreamFailed) {
			return err
		}
	}
	if err := responsesStreamFailure(name, "", msg); !errors.Is(err, ErrStreamFailed) {
		return err
	}
	if top.Error.Type == "invalid_request_error" {
		return NewLLMError(name, 0, fmt.Errorf("%s: %w", detail, ErrStreamFailed))
	}
	return NewLLMError(name, 0, errors.New(detail))
}

// extractSDKStatusCode uses reflection to read the StatusCode field from the
// openai-go SDK's internal apierror.Error type, which we cannot import directly.
func extractSDKStatusCode(err error) int {
	if err == nil {
		return 0
	}
	v := reflect.ValueOf(err)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		f := v.FieldByName("StatusCode")
		if f.IsValid() && f.CanInt() {
			return int(f.Int())
		}
	}
	return 0
}
