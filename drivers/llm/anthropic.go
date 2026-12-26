package llm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"

	"github.com/rnixai/rnix/internal/jsonnum"
)

var (
	_ LLMDriver         = (*AnthropicDriver)(nil)
	_ ToolCallingDriver = (*AnthropicDriver)(nil)
	_ HealthChecker     = (*AnthropicDriver)(nil)
)

// AnthropicDriver implements LLMDriver, ToolCallingDriver, and HealthChecker
// using the official anthropic-sdk-go SDK.
type AnthropicDriver struct {
	client           anthropic.Client
	name             string
	defaultModel     string
	defaultTimeout   time.Duration
	defaultMaxTokens int
	// maxTokensExplicit records whether max_tokens came from configuration
	// (WithAnthropicMaxTokens) rather than the 4096 constructor default, so the
	// thinking-aware default (Story 79.1 AC5) never overrides an operator value.
	maxTokensExplicit bool
	thinkingBudget    int
	effort            string
	thinkingMode      string
	thinkingDisplay   string
	thinkingBinding   string
	// bindingControls: the endpoint understands the thinking-binding beta
	// (Story 79.7 D4) — the official API, or an operator who opted into
	// strict mode. Gates the proactive prefix_rewritten → drop_block path.
	bindingControls bool
	officialAPI     bool
	missingKey      missingKeyEnv
}

// Story 79.1 AC5: default max_tokens when a request carries thinking and no
// max_tokens was configured. Thinking tokens count toward max_tokens, and the
// official guidance for high effort levels starts at tens of thousands
// (platform.claude.com/docs/en/build-with-claude/effort). The call-path value
// stays below anthropic-sdk-go's CalculateNonStreamingTimeout guard
// (expected time = 1h × max_tokens / 128000 > 10min ⇒ client-side error at
// ~21333), which rejects large non-streaming requests before they are sent.
const (
	anthropicThinkingMaxTokensStream = 32000
	anthropicThinkingMaxTokensCall   = 16000
	anthropicBaseMaxTokens           = 4096
	// anthropicMaxTokensStream is the streaming default without thinking; see
	// minOutputTokens for the models and endpoints that get less.
	anthropicMaxTokensStream = 32000
	// anthropicCompatMaxOutput bounds a raised default on non-Anthropic hosts.
	anthropicCompatMaxOutput = 8192
	// anthropicDefaultThinkingDisplay (Story 79.1 D2): some models default
	// display to "omitted" (signature only, empty text), which hides reasoning
	// from the dashboard. Billing is identical either way.
	anthropicDefaultThinkingDisplay = "summarized"
	// anthropicThinkingModeOmit is the ONE reserved thinking_mode value that is
	// not passed through: it sends no thinking field at all (effort still
	// sent), restoring the pre-79.1 effort-only request shape for endpoints
	// that reject "adaptive" (e.g. Claude 4.5) without forcing a thinking type.
	anthropicThinkingModeOmit = "omit"
	// Story 79.3 — preserved-thinking prefix-check controls (official:
	// build-with-claude/preserved-thinking/prefix-checks).
	anthropicThinkingBindingBeta   = "thinking-binding-controls-2026-08-01"
	anthropicBindingMismatchMarker = "The block is bound to a different conversation"
)

// AnthropicOption configures an AnthropicDriver.
type AnthropicOption func(*anthropicDriverConfig)

type anthropicDriverConfig struct {
	model             string
	timeout           time.Duration
	sdkOpts           []option.RequestOption
	maxTokens         int
	maxTokensExplicit bool
	thinkingBudget    int
	effort            string
	thinkingMode      string
	thinkingDisplay   string
	thinkingBinding   string
	baseURL           string
	missingKey        missingKeyEnv
}

func WithAnthropicModel(model string) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.model = model }
}

func WithAnthropicTimeout(timeout time.Duration) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.timeout = timeout }
}

// WithAnthropicKey sets the API key for the Anthropic client.
func WithAnthropicKey(key string) AnthropicOption {
	return func(c *anthropicDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, option.WithAPIKey(key))
	}
}

// WithAnthropicBaseURL overrides the default Anthropic API base URL.
func WithAnthropicBaseURL(baseURL string) AnthropicOption {
	return func(c *anthropicDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, option.WithBaseURL(baseURL))
		c.baseURL = baseURL
	}
}

// WithAnthropicMissingKeyEnv marks the driver as configured with an api_key_env
// that is not set: requests fail with ErrAuth instead of being sent.
func WithAnthropicMissingKeyEnv(env string) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.missingKey = missingKeyEnv(env) }
}

// anthropicOfficialEndpoint reports whether baseURL (or, when empty, the
// ANTHROPIC_BASE_URL the SDK falls back to) is the official API. Compatible
// endpoints (DeepSeek /anthropic, proxies) do not understand the binding
// beta, so the proactive path must leave their requests untouched.
func anthropicOfficialEndpoint(baseURL string) bool {
	if baseURL == "" {
		baseURL = os.Getenv("ANTHROPIC_BASE_URL")
	}
	if baseURL == "" {
		return true
	}
	u, err := url.Parse(baseURL)
	return err == nil && u.Hostname() == "api.anthropic.com"
}

// WithAnthropicHTTPClient sets a custom HTTP client (useful for testing).
// Story 56.2 added this so httptest can be injected directly without relying
// on the SDK to construct its default client.
func WithAnthropicHTTPClient(client option.HTTPClient) AnthropicOption {
	return func(c *anthropicDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, option.WithHTTPClient(client))
	}
}

// WithAnthropicMaxTokens sets the default max output tokens.
func WithAnthropicMaxTokens(n int) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.maxTokens = n; c.maxTokensExplicit = n > 0 }
}

// WithAnthropicThinkingBudget sets thinking.budget_tokens for extended
// (manual) thinking — thinking.type "enabled". Per the official docs
// (platform.claude.com/docs/en/build-with-claude/extended-thinking): it is the
// only thinking mode on Claude 4.5-series models, deprecated on Claude 4.6,
// and rejected with HTTP 400 on Claude 4.7 and later. DeepSeek's /anthropic
// endpoint ignores budget_tokens (api-docs.deepseek.com/guides/anthropic_api).
// When thinking_mode is unset and no effort is configured, a positive budget
// selects type "enabled" (Story 79.1 AC2 rule 3).
func WithAnthropicThinkingBudget(n int) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.thinkingBudget = n }
}

// WithAnthropicEffort sets MessageNewParams.OutputConfig.Effort. The value is
// passed through verbatim — OutputConfigEffort is an open string type with no
// runtime validation, so vendor-future levels work without a code change; the
// SDK predefined constants are reference only, NOT a whitelist. Story 79.1
// AC3: effort is independent of the thinking type — it is always sent when
// set, alongside budget_tokens when thinking_mode is "enabled" (the official
// Claude Opus 4.5 shape). Empty = unset.
func WithAnthropicEffort(effort string) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.effort = effort }
}

// WithAnthropicThinkingMode sets thinking.type verbatim (Story 79.1 D1). No
// validation and no model-name inference: "adaptive", "enabled", "disabled",
// "between_tools" (Claude Sonnet 5.5) and any future type pass through; a value
// the model rejects comes back as the API's own HTTP 400. Empty = derive:
// effort set → "adaptive"; else thinking_budget > 0 → "enabled"; else omit.
// The single reserved value "omit" is NOT passed through: it suppresses the
// thinking field entirely (effort is still sent).
func WithAnthropicThinkingMode(mode string) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.thinkingMode = mode }
}

// WithAnthropicThinkingDisplay sets thinking.display verbatim for the adaptive
// and enabled types (Story 79.1 D2). Empty = "summarized".
func WithAnthropicThinkingDisplay(display string) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.thinkingDisplay = display }
}

// WithAnthropicThinkingBinding sets the strict prefix-check mode (Story 79.3
// AC4): "error" sends the thinking-binding beta header with
// prefix_mismatch_behavior "error" on every adaptive request, so the silent
// "invalid thinking reaches the model" case on Claude 5.5 becomes an explicit
// 400 that the kernel recovers from. "" (default) sends nothing.
func WithAnthropicThinkingBinding(mode string) AnthropicOption {
	return func(c *anthropicDriverConfig) { c.thinkingBinding = mode }
}

// WithAnthropicSDKOption appends a raw SDK request option.
func WithAnthropicSDKOption(opt option.RequestOption) AnthropicOption {
	return func(c *anthropicDriverConfig) {
		c.sdkOpts = append(c.sdkOpts, opt)
	}
}

// NewAnthropicDriver creates a new driver backed by the official anthropic-sdk-go.
// By default the SDK reads ANTHROPIC_API_KEY from the env.
func NewAnthropicDriver(name string, opts ...AnthropicOption) *AnthropicDriver {
	cfg := anthropicDriverConfig{
		timeout:   DefaultTimeout,
		maxTokens: anthropicBaseMaxTokens,
	}
	for _, o := range opts {
		o(&cfg)
	}
	// 56.2 raw capture: anthropic-sdk-go 的 option.Middleware 是 type alias 到
	// 同款 func 签名（drivers/llm/raw_capture.go 共享函数）；middleware 与
	// SDK base url / api key 注入正交，不影响测试 httptest 路径。
	cfg.sdkOpts = append(cfg.sdkOpts, option.WithMiddleware(captureMiddlewareFunc), option.WithMiddleware(idleActivityMiddleware))
	// Story 79.4 D1: rate-limit responses bypass SDK retry (kernel Epic 73
	// owns them); prepended = outside raw capture. See noSDKRetryOnRateLimit.
	cfg.sdkOpts = append([]option.RequestOption{option.WithMiddleware(noSDKRetryOnRateLimit)}, cfg.sdkOpts...)
	if thirdPartyBaseURL(cfg.baseURL, "api.anthropic.com") {
		cfg.sdkOpts = append(cfg.sdkOpts, option.WithoutEnvironmentDefaults())
	}
	client := anthropic.NewClient(cfg.sdkOpts...)
	return &AnthropicDriver{
		client:            client,
		name:              name,
		defaultModel:      cfg.model,
		defaultTimeout:    cfg.timeout,
		defaultMaxTokens:  cfg.maxTokens,
		maxTokensExplicit: cfg.maxTokensExplicit,
		thinkingBudget:    cfg.thinkingBudget,
		effort:            cfg.effort,
		thinkingMode:      cfg.thinkingMode,
		thinkingDisplay:   cfg.thinkingDisplay,
		thinkingBinding:   cfg.thinkingBinding,
		bindingControls:   cfg.thinkingBinding != "" || anthropicOfficialEndpoint(cfg.baseURL),
		officialAPI:       anthropicOfficialEndpoint(cfg.baseURL),
		missingKey:        cfg.missingKey,
	}
}

func (d *AnthropicDriver) Info() DriverInfo {
	return DriverInfo{
		Name:            d.name,
		Provider:        d.name,
		DefaultModel:    d.defaultModel,
		DriverType:      DriverAnthropic,
		ReasoningEffort: d.effort,
	}
}

// HealthCheck performs a lightweight GET /models check.
func (d *AnthropicDriver) HealthCheck(ctx context.Context) error {
	if err := d.missingKey.err(d.name); err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	_, err := d.client.Models.List(ctx, anthropic.ModelListParams{})
	if err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	return nil
}

// --- Message conversion ---

func (d *AnthropicDriver) buildSDKMessages(req LLMRequest) []anthropic.MessageParam {
	if len(req.Messages) > 0 {
		return convertMessagesToAnthropic(req.Messages)
	}
	if req.Intent != "" {
		return []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(req.Intent)),
		}
	}
	return nil
}

func convertMessagesToAnthropic(msgs []Message) []anthropic.MessageParam {
	var result []anthropic.MessageParam
	for _, m := range msgs {
		switch m.Role {
		case "system":
			// System messages are handled separately via MessageNewParams.System
			continue
		case "user":
			result = append(result, anthropic.NewUserMessage(anthropic.NewTextBlock(m.Content)))
		case "assistant":
			result = append(result, buildAnthropicAssistantMsg(m))
		case "tool":
			result = append(result, anthropic.NewUserMessage(
				anthropic.NewToolResultBlock(m.ToolCallID, m.Content, m.IsError),
			))
		default:
			result = append(result, anthropic.NewUserMessage(anthropic.NewTextBlock(m.Content)))
		}
	}
	return result
}

// buildAnthropicAssistantMsg assembles an assistant turn for the SDK.
// Block order is mandated by the Anthropic API: thinking blocks must come
// first, then text, then tool_use. Without this ordering deepseek's
// anthropic-compatible endpoint rejects the request with
// "content[].thinking must be passed back to the API".
func buildAnthropicAssistantMsg(m Message) anthropic.MessageParam {
	var blocks []anthropic.ContentBlockParamUnion
	// Anthropic-style endpoints reject the next turn unless every thinking
	// block from the previous assistant turn is echoed verbatim. Pass them
	// through unconditionally — empty Thinking/Data is still a valid block
	// and trying to be clever here re-introduces the original 400 error.
	for _, rb := range m.ReasoningBlocks {
		switch rb.Type {
		case "thinking":
			blocks = append(blocks, anthropic.NewThinkingBlock(rb.Signature, rb.Thinking))
		case "redacted_thinking":
			blocks = append(blocks, anthropic.NewRedactedThinkingBlock(rb.Data))
		}
	}
	if m.Content != "" {
		blocks = append(blocks, anthropic.NewTextBlock(m.Content))
	}
	for _, tc := range m.ToolCalls {
		blocks = append(blocks, anthropic.ContentBlockParamUnion{
			OfToolUse: &anthropic.ToolUseBlockParam{
				ID:    tc.ID,
				Name:  tc.Name,
				Input: anthropicToolInput(tc.Input),
			},
		})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, anthropic.NewTextBlock(""))
	}
	return anthropic.NewAssistantMessage(blocks...)
}

// anthropicToolInput encodes a replayed tool_use input as a JSON object.
// ToolUseBlockParam.Input is `any`: a []byte there is marshalled by
// encoding/json as a base64 STRING, which the API rejects with 400
// "tool_use.input: Input should be an object" on every request that echoes a
// tool call. json.RawMessage is marshalled verbatim. A nil or empty input
// (no arguments, or arguments that failed to parse) is sent as {} — the API
// requires an object, never null.
func anthropicToolInput(in map[string]any) json.RawMessage {
	if len(in) == 0 {
		return json.RawMessage("{}")
	}
	b, err := json.Marshal(in)
	if err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(b)
}

// --- Tool conversion ---

func convertToolDefsToAnthropic(tools []ToolDef) []anthropic.ToolUnionParam {
	if len(tools) == 0 {
		return nil
	}
	result := make([]anthropic.ToolUnionParam, len(tools))
	for i, td := range tools {
		tp := anthropic.ToolParam{
			Name:        td.Name,
			InputSchema: convertToolSchemaToAnthropic(td.Parameters),
		}
		if td.Description != "" {
			tp.Description = anthropic.String(td.Description)
		}
		result[i] = anthropic.ToolUnionParam{OfTool: &tp}
	}
	return result
}

func convertToolSchemaToAnthropic(params map[string]any) anthropic.ToolInputSchemaParam {
	schema := anthropic.ToolInputSchemaParam{}
	if props, ok := params["properties"]; ok {
		schema.Properties = props
	} else {
		// Defense: deepseek's anthropic-compatible endpoint rejects
		// `parameters: null` with 400 "null is not of types boolean, object".
		// Drivers that omit Parameters entirely (legitimate "no-arg tool")
		// must still produce an empty object schema, not null.
		schema.Properties = map[string]any{}
	}
	if req, ok := params["required"]; ok {
		if arr, ok := req.([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					schema.Required = append(schema.Required, s)
				}
			}
		} else if arr, ok := req.([]string); ok {
			schema.Required = append(schema.Required, arr...)
		}
	}
	// Everything else must survive too: "$ref"s in properties point into "$defs".
	// The SDK writes ExtraFields in random order, which would break the prompt
	// cache, so a schema with more fields is encoded here.
	full := map[string]any{"type": "object", "properties": schema.Properties}
	if len(schema.Required) > 0 {
		full["required"] = schema.Required
	}
	extra := false
	for key, v := range params {
		switch key {
		case "type", "properties", "required":
		default:
			full[key] = v
			extra = true
		}
	}
	if !extra {
		return schema
	}
	raw, err := json.Marshal(full)
	if err != nil {
		return schema
	}
	return param.Override[anthropic.ToolInputSchemaParam](json.RawMessage(raw))
}

// --- Params building ---

func (d *AnthropicDriver) resolveModel(req LLMRequest) anthropic.Model {
	if req.Model != "" {
		return anthropic.Model(req.Model)
	}
	return anthropic.Model(d.defaultModel)
}

// resolveEffort returns the per-request reasoning effort override, or the
// driver instance default (d.effort) when the request leaves it empty.
// Mirrors resolveModel; value is passed through verbatim (no validation).
func (d *AnthropicDriver) resolveEffort(req LLMRequest) string {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return d.effort
}

// resolveThinkingMode implements Story 79.1 AC2's three-level fallback:
// explicit thinking_mode > "adaptive" when effort is set > "enabled" when a
// budget is set > "" (no thinking field). Verbatim — no whitelist.
func (d *AnthropicDriver) resolveThinkingMode(effort string) string {
	switch {
	case d.thinkingMode == anthropicThinkingModeOmit:
		return ""
	case d.thinkingMode != "":
		return d.thinkingMode
	case effort != "":
		return "adaptive"
	case d.thinkingBudget > 0:
		return "enabled"
	default:
		return ""
	}
}

// buildParams builds params for the default (streaming) transport. Kept as
// the two-argument entry point used across the test suite.
func (d *AnthropicDriver) buildParams(req LLMRequest, tools []ToolDef) anthropic.MessageNewParams {
	params, _ := d.buildParamsFor(req, tools, true)
	return params
}

// buildParamsFor builds the request params plus any request options needed
// for fields the SDK union cannot express (a thinking.type outside
// enabled/disabled/adaptive is injected as raw JSON, Story 79.1 AC2).
// streaming selects the thinking-aware default max_tokens (AC5).
func (d *AnthropicDriver) buildParamsFor(req LLMRequest, tools []ToolDef, streaming bool) (anthropic.MessageNewParams, []option.RequestOption) {
	effort := d.resolveEffort(req)
	mode := d.resolveThinkingMode(effort)

	// Story 79.3: prefix-check controls. A latched process (kernel-set
	// drop_block) overrides the provider's strict "error" mode.
	binding := d.thinkingBinding
	if d.thinkingMode == anthropicThinkingModeOmit {
		// Strict mode respects an explicit "send no thinking field" (omit is
		// for endpoints that reject it). The kernel latch below still applies:
		// it is only ever set after the real Anthropic prefix-check 400.
		binding = ""
	}
	reqBinding := req.ThinkingBinding
	if reqBinding == ThinkingBindingPrefixRewritten {
		// Story 79.7: the kernel rewrote this process's prefix. Drop the
		// now-invalid blocks only where that is free: an endpoint with
		// binding controls AND adaptive thinking already chosen by config.
		// Anything else keeps the request byte-identical — no strip-all (that
		// would discard all preserved thinking on configs that never
		// mismatch), and no turning thinking on for an unset mode.
		if d.bindingControls && mode == "adaptive" && d.thinkingMode != anthropicThinkingModeOmit {
			reqBinding = ThinkingBindingDropBlock
		} else {
			reqBinding = ""
		}
	}
	if reqBinding != "" {
		binding = reqBinding
	}
	bindable := mode == "" || mode == "adaptive"
	if binding != "" && mode == "" {
		// Models with preserved thinking think adaptively by default, so
		// stating adaptive explicitly changes nothing else (official docs) —
		// and block_binding needs a thinking object to live in.
		mode = "adaptive"
	}
	if binding == ThinkingBindingDropBlock && !bindable {
		// drop_block is a 400 unless thinking is adaptive. Fall back to the
		// documented manual removal: strip EVERY thinking/redacted_thinking
		// block (rnix sends consecutive same-role tool-result messages, where
		// the docs require removing all of them, not just a suffix). req is a
		// value copy; stripReasoningBlocks never touches the caller's slice.
		req.Messages = stripReasoningBlocks(req.Messages)
	}
	thinkingOn := mode != "" && mode != "disabled"

	maxTokens := int64(req.MaxTokens)
	if maxTokens <= 0 {
		switch {
		case d.maxTokensExplicit:
			maxTokens = int64(d.defaultMaxTokens)
		case thinkingOn && streaming:
			maxTokens = anthropicThinkingMaxTokensStream
		case thinkingOn:
			maxTokens = anthropicThinkingMaxTokensCall
			// The SDK also enforces per-model non-streaming caps (e.g. 8192 for
			// Claude Opus 4 / 4.1); stay under them so the default never fails
			// client-side.
			if limit, ok := constant.ModelNonStreamingTokens[string(d.resolveModel(req))]; ok && int64(limit) < maxTokens {
				maxTokens = int64(limit)
			}
		case streaming:
			// 4096 cuts off ordinary file writes mid-arguments. Streaming has no
			// client-side size guard, so ask for more wherever it is accepted.
			req.MinOutputTokens = max(req.MinOutputTokens, anthropicMaxTokensStream)
			maxTokens = max(int64(d.defaultMaxTokens), int64(d.minOutputTokens(req)))
		default:
			maxTokens = max(int64(d.defaultMaxTokens), int64(d.minOutputTokens(req)))
		}
	}

	params := anthropic.MessageNewParams{
		Model:     d.resolveModel(req),
		Messages:  d.buildSDKMessages(req),
		MaxTokens: maxTokens,
	}

	// AC3: effort is independent of the thinking type.
	if effort != "" {
		params.OutputConfig.Effort = anthropic.OutputConfigEffort(effort)
	}

	display := d.thinkingDisplay
	if display == "" {
		display = anthropicDefaultThinkingDisplay
	}
	var reqOpts []option.RequestOption
	switch mode {
	case "":
		// No thinking field — byte-identical to the pre-79.1 request.
	case "adaptive":
		params.Thinking.OfAdaptive = &anthropic.ThinkingConfigAdaptiveParam{
			Display: anthropic.ThinkingConfigAdaptiveDisplay(display),
		}
	case "enabled":
		params.Thinking = anthropic.ThinkingConfigParamOfEnabled(int64(d.thinkingBudget))
		params.Thinking.OfEnabled.Display = anthropic.ThinkingConfigEnabledDisplay(display)
		// budget_tokens must be < max_tokens. Add the 4096 base as headroom —
		// not the (larger) thinking default — so a call-path request does not
		// overshoot the SDK's non-streaming guard (see constants above).
		if params.MaxTokens <= int64(d.thinkingBudget) {
			params.MaxTokens = int64(d.thinkingBudget) + anthropicBaseMaxTokens
		}
	case "disabled":
		params.Thinking.OfDisabled = &anthropic.ThinkingConfigDisabledParam{}
	default:
		// Outside the SDK union (e.g. "between_tools"): inject verbatim, no display.
		reqOpts = append(reqOpts, option.WithJSONSet("thinking", map[string]any{"type": mode}))
	}
	if binding != "" && bindable {
		reqOpts = append(reqOpts,
			option.WithHeaderAdd("anthropic-beta", anthropicThinkingBindingBeta),
			option.WithJSONSet("thinking.block_binding.prefix_mismatch_behavior", binding))
	}

	if req.SystemPrompt != "" {
		params.System = []anthropic.TextBlockParam{
			{Text: req.SystemPrompt, CacheControl: anthropic.NewCacheControlEphemeralParam()},
		}
	}

	if req.Temperature != nil {
		params.Temperature = anthropic.Float(*req.Temperature)
	}

	if sdkTools := convertToolDefsToAnthropic(tools); len(sdkTools) > 0 {
		applyCacheControlToLastTool(sdkTools)
		params.Tools = sdkTools
	}

	applyCacheControlToMessageHistory(params.Messages)

	return params, reqOpts
}

// minOutputTokens resolves LLMRequest.MinOutputTokens against what the endpoint
// is known to accept: compatible endpoints may cap output lower than Claude.
func (d *AnthropicDriver) minOutputTokens(req LLMRequest) int {
	n := req.MinOutputTokens
	if strings.Contains(string(d.resolveModel(req)), "claude-3") {
		return 0 // these models cap output at 4096–8192 themselves
	}
	if !d.officialAPI {
		n = min(n, anthropicCompatMaxOutput)
	}
	if limit, ok := constant.ModelNonStreamingTokens[string(d.resolveModel(req))]; ok {
		n = min(n, limit)
	}
	return n
}

// --- Cache control helpers ---

func applyCacheControlToLastTool(tools []anthropic.ToolUnionParam) {
	if len(tools) == 0 {
		return
	}
	last := &tools[len(tools)-1]
	if last.OfTool != nil {
		last.OfTool.CacheControl = anthropic.NewCacheControlEphemeralParam()
	}
}

// applyCacheControlToMessageHistory puts the breakpoint on the last message, so
// that the next request reads everything sent so far from the cache. In a tool
// loop the last message is a tool result, which does not change again.
func applyCacheControlToMessageHistory(msgs []anthropic.MessageParam) {
	if len(msgs) < 2 {
		return
	}
	target := &msgs[len(msgs)-1]
	for i := range slices.Backward(target.Content) {
		if t := target.Content[i].OfText; t != nil && t.Text == "" {
			continue // the API rejects cache_control on empty text
		}
		cc := target.Content[i].GetCacheControl()
		if cc != nil {
			*cc = anthropic.NewCacheControlEphemeralParam()
			return
		}
	}
}

// --- Call / CallWithTools ---

func (d *AnthropicDriver) callInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	params, reqOpts := d.buildParamsFor(req, tools, false)
	// Without a request timeout the SDK refuses a large max_tokens on its own
	// ("streaming is required…"). ctx is the real limit and always ends first.
	reqOpts = append(reqOpts, option.WithRequestTimeout(timeout+time.Minute))
	msg, err := d.client.Messages.New(ctx, params, reqOpts...)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, NewLLMError(d.name, 0, ErrTimeout)
		}
		return nil, d.classifyError(err)
	}
	return d.convertMessage(msg), nil
}

func (d *AnthropicDriver) Call(ctx context.Context, req LLMRequest) (*LLMResponse, error) {
	return d.callInternal(ctx, req, nil)
}

func (d *AnthropicDriver) CallWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	return d.callInternal(ctx, req, tools)
}

func (d *AnthropicDriver) convertMessage(msg *anthropic.Message) *LLMResponse {
	resp := &LLMResponse{
		InputTokens:              int(msg.Usage.InputTokens),
		OutputTokens:             int(msg.Usage.OutputTokens),
		CachedInputTokens:        int(msg.Usage.CacheReadInputTokens),
		CacheCreationInputTokens: int(msg.Usage.CacheCreationInputTokens),
		ReasoningTokens:          int(msg.Usage.OutputTokensDetails.ThinkingTokens), // Story 79.6
		TokensUsed:               int(msg.Usage.InputTokens + msg.Usage.OutputTokens),
		StopReason:               string(msg.StopReason), // Story 79.2, verbatim
		ThinkingDropped:          countPrefixBindingDrops(msg.RawJSON()),
	}

	var textParts, thinkingParts []string
	for _, block := range msg.Content {
		switch variant := block.AsAny().(type) {
		case anthropic.TextBlock:
			clean, reasoning, hadSep := extractDeepSeekThinking(variant.Text)
			textParts = append(textParts, clean)
			if hadSep && reasoning != "" {
				thinkingParts = append(thinkingParts, reasoning)
				resp.ReasoningBlocks = append(resp.ReasoningBlocks, ReasoningBlock{
					Type:     "thinking",
					Thinking: reasoning,
				})
			}
		case anthropic.ThinkingBlock:
			thinkingParts = append(thinkingParts, variant.Thinking)
			resp.ReasoningBlocks = append(resp.ReasoningBlocks, ReasoningBlock{
				Type:      "thinking",
				Thinking:  variant.Thinking,
				Signature: variant.Signature,
			})
		case anthropic.RedactedThinkingBlock:
			resp.ReasoningBlocks = append(resp.ReasoningBlocks, ReasoningBlock{
				Type: "redacted_thinking",
				Data: variant.Data,
			})
		case anthropic.ToolUseBlock:
			tc := ToolCall{
				ID:   variant.ID,
				Name: variant.Name,
			}
			if len(variant.Input) > 0 {
				input, err := jsonnum.Object(variant.Input)
				if err != nil {
					tc.ParseError = fmt.Sprintf("invalid input JSON: %v; raw: %.200s", err, variant.Input)
				} else {
					tc.Input = input
				}
			}
			resp.ToolCalls = append(resp.ToolCalls, tc)
		}
	}
	resp.Content = strings.Join(textParts, "")
	resp.Reasoning = strings.Join(thinkingParts, "")
	return resp
}

// --- Stream / StreamWithTools ---

func (d *AnthropicDriver) streamInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	// Timeout applies as an idle timeout on the SSE event stream (see streamtimeout.go).
	parent := ctx
	ctx, idle, cancel := NewIdleTimer(parent, timeout)

	params, reqOpts := d.buildParamsFor(req, tools, true)
	stream := d.client.Messages.NewStreaming(ctx, params, reqOpts...)

	ch := make(chan StreamEvent, streamChanBuffer)

	go func() {
		defer close(ch)
		defer cancel()
		defer stream.Close()

		acc := anthropic.Message{}
		var thinkingDropped int
		toolArgs := map[int64]*strings.Builder{} // raw tool input JSON by block index

		for stream.Next() {
			idle.Reset()
			event := stream.Current()
			if err := acc.Accumulate(event); err != nil {
				log.Printf("[llm] anthropic [%s]: accumulate error: %v", d.name, err)
			}
			// Story 79.3: input_transformations rides on message_start.message
			// when streaming.
			if ms, ok := event.AsAny().(anthropic.MessageStartEvent); ok {
				thinkingDropped = countPrefixBindingDrops(ms.Message.RawJSON())
			}

			switch variant := event.AsAny().(type) {
			case anthropic.ContentBlockDeltaEvent:
				switch delta := variant.Delta.AsAny().(type) {
				case anthropic.TextDelta:
					if delta.Text != "" {
						select {
						case ch <- StreamEvent{Type: "content", Content: delta.Text}:
						case <-ctx.Done():
							return
						}
					}
				case anthropic.InputJSONDelta:
					if toolArgs[variant.Index] == nil {
						toolArgs[variant.Index] = &strings.Builder{}
					}
					toolArgs[variant.Index].WriteString(delta.PartialJSON)
				case anthropic.ThinkingDelta:
					if delta.Thinking != "" {
						select {
						case ch <- StreamEvent{Type: "reasoning", Content: delta.Thinking}:
						case <-ctx.Done():
							return
						}
					}
				}
			}
		}

		if err := stream.Err(); err != nil {
			sendFinal(parent, ch, StreamEvent{Type: "error", Err: streamEndError(ctx, d.name, err, d.classifyError)})
			return
		}
		if acc.StopReason == "" {
			sendFinal(parent, ch, StreamEvent{Type: "error", Err: errNoStopReason(d.name)})
			return
		}

		// Build done event from accumulated message
		evt := StreamEvent{
			Type:                     "done",
			InputTokens:              int(acc.Usage.InputTokens),
			OutputTokens:             int(acc.Usage.OutputTokens),
			CachedInputTokens:        int(acc.Usage.CacheReadInputTokens),
			CacheCreationInputTokens: int(acc.Usage.CacheCreationInputTokens),
			ReasoningTokens:          int(acc.Usage.OutputTokensDetails.ThinkingTokens), // Story 79.6
			TokensUsed:               int(acc.Usage.InputTokens + acc.Usage.OutputTokens),
			StopReason:               string(acc.StopReason), // Story 79.2, verbatim
			ThinkingDropped:          thinkingDropped,
		}

		// Extract reasoning blocks and tool calls from accumulated content.
		// populateDoneEventFromAcc also re-processes TextBlocks through
		// extractDeepSeekThinking so any DeepSeek-style textual thinking
		// separators in acc.Content are scrubbed from the final evt.Content
		// (vfsfile.go's done branch resets the streamed accumulator with
		// the cleaned version when evt.Content != "").
		populateDoneEventFromAcc(&acc, &evt)
		markCutOffToolCalls(&acc, toolArgs, &evt)

		sendFinal(parent, ch, evt)
	}()

	return ch, nil
}

func (d *AnthropicDriver) Stream(ctx context.Context, req LLMRequest) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, nil)
}

func (d *AnthropicDriver) StreamWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, tools)
}

// --- Error classification ---

func (d *AnthropicDriver) classifyError(err error) error {
	if apiErr, ok := errors.AsType[*anthropic.Error](err); ok {
		// Story 73.2 / AC2 + D1: anthropic.Error is an exported ALIAS of
		// apierror.Error (aliases.go:17), so Response.Header is a direct
		// field read — no reflection. The SDK's own Error() dereferences
		// Request AND Response, so a nil Response/Request (some construction
		// paths) must be guarded BEFORE taking msg — otherwise the 429
		// handling path panics, turning a recoverable throttle into a crash.
		// Missing headers are the norm (6 of 13 captured 429s) — nil here
		// just degrades to body parsing / local backoff.
		// hdr needs only Response; msg needs BOTH (the SDK's Error()
		// dereferences Request and Response). Keeping the two reads fused
		// discarded a parseable Retry-After header whenever Request alone was
		// nil (review 2026-08-03) — split as openai_official does.
		var hdr http.Header
		var msg string
		if apiErr.Response != nil {
			hdr = apiErr.Response.Header
		}
		if apiErr.Response != nil && apiErr.Request != nil {
			msg = err.Error()
		} else {
			msg = fmt.Sprintf("status %d", apiErr.StatusCode)
		}
		// The SDK text opens with the URL and request IDs. Exit reasons keep only
		// the start of an error, so the API's own explanation goes first.
		if said := anthropicErrorMessage(apiErr.RawJSON()); said != "" {
			msg = said + " (" + msg + ")"
		}
		status := apiErr.StatusCode
		if status > 0 && status < 400 {
			// An error event inside an HTTP 200 stream: only its type tells what
			// went wrong, and the response headers predate it.
			hdr = nil
			status = anthropicStreamErrorStatus(string(apiErr.Type()))
		}
		retryAfter, resetAt, source, _ := resolveRateLimitWait(hdr, msg, time.Now())
		switch status {
		case 401:
			return NewLLMError(d.name, 401, fmt.Errorf("%s: %w", msg, ErrAuth))
		case 403:
			return NewLLMError(d.name, 403, fmt.Errorf("%s: %w", msg, ErrAuth))
		case 413:
			return NewLLMError(d.name, 413, fmt.Errorf("%s: %w", msg, ErrContextLength))
		case 429:
			// Story 73.1 / AC4: split retryable throttle from terminal quota
			// using the provider's own body. Anthropic exposes no structured
			// error.type here, so the message is the only evidence.
			return NewLLMError(d.name, 429, NewRateLimitErrorWithWait(classifyRateLimitBody(msg, ""), msg, retryAfter, resetAt, source))
		case 529, 503:
			// Story 73.1 / AC3: server overload is its own class — not a rate
			// limit — so 73.3's quota suspension never swallows a service blip.
			return NewLLMError(d.name, status, NewRateLimitErrorWithWait(KindOverload, msg, retryAfter, resetAt, source))
		case 402:
			// DeepSeek "Insufficient Balance" (api-docs.deepseek.com/quick_start/error_codes),
			// served on both its OpenAI-format and /anthropic endpoints. Terminal:
			// retrying cannot top up the account, so it joins the quota class
			// (73.3 suspension) instead of falling through as a generic error.
			return NewLLMError(d.name, 402, NewRateLimitErrorWithWait(KindQuota, msg, retryAfter, resetAt, source))
		case 404:
			return NewLLMError(d.name, 404, fmt.Errorf("%s: %w", msg, ErrModelNotFound))
		case 400:
			// Story 79.3: checked FIRST — the context/token substring rule
			// below would otherwise claim it. Official guidance: match only
			// this sentence; the rest of the message wording can change.
			if strings.Contains(msg, anthropicBindingMismatchMarker) {
				return NewLLMError(d.name, 400, fmt.Errorf("%s: %w", msg, ErrThinkingBindingMismatch))
			}
			if isContextLengthMessage(msg) {
				return NewLLMError(d.name, 400, fmt.Errorf("%s: %w", msg, ErrContextLength))
			}
			return NewLLMError(d.name, 400, fmt.Errorf("%s", msg))
		default:
			if apiErr.StatusCode > 0 {
				return NewLLMError(d.name, status, fmt.Errorf("%s", msg))
			}
		}
	}
	log.Printf("[llm] anthropic [%s]: unclassified error type %T: %v", d.name, err, err)
	return fmt.Errorf("anthropic [%s]: %w", d.name, err)
}

// anthropicErrorMessage returns error.message of an API error body, or "".
func anthropicErrorMessage(raw string) string {
	var body struct {
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &body) != nil {
		return ""
	}
	return strings.TrimSpace(cmp.Or(body.Error.Message, body.Message))
}

// anthropicStreamErrorStatus gives the HTTP status a mid-stream error type would
// have had. Server-side failures map to 503: the SDK cannot retry once the
// stream has started, so the kernel's backoff has to. 0 = unknown type.
func anthropicStreamErrorStatus(errType string) int {
	switch errType {
	case "rate_limit_error":
		return 429
	case "overloaded_error":
		return 529
	case "api_error", "timeout_error":
		return 503
	case "billing_error":
		return 402
	case "authentication_error":
		return 401
	case "permission_error":
		return 403
	case "not_found_error":
		return 404
	case "request_too_large":
		return 413
	case "invalid_request_error":
		return 400
	default:
		return 0
	}
}

// --- DeepSeek thinking-block textual leak handling ---

// DeepSeek's anthropic-compat endpoint occasionally embeds thinking content
// inside TextBlock.Text using these literal separators instead of using the
// SDK's structured ThinkingBlock. They contain U+FF5C (FULLWIDTH VERTICAL
// LINE) and U+2581 (LOWER ONE EIGHTH BLOCK), so byte-level matching on the
// UTF-8 form is sufficient.
const (
	deepSeekThinkBegin = "<｜begin▁of▁thinking｜>"
	deepSeekThinkEnd   = "<｜end▁of▁thinking｜>"
)

// populateDoneEventFromAcc fills the reasoning/tool/leak-related fields of
// a "done" StreamEvent from the SDK's accumulated message content. It is
// extracted from streamInternal so leak handling can be unit-tested
// without a real SSE round-trip.
func populateDoneEventFromAcc(acc *anthropic.Message, evt *StreamEvent) {
	var cleanedTextParts []string
	var anyTextLeaked bool
	for _, block := range acc.Content {
		switch variant := block.AsAny().(type) {
		case anthropic.TextBlock:
			clean, reasoning, hadSep := extractDeepSeekThinking(variant.Text)
			cleanedTextParts = append(cleanedTextParts, clean)
			if hadSep {
				anyTextLeaked = true
				if reasoning != "" {
					evt.ReasoningBlocks = append(evt.ReasoningBlocks, ReasoningBlock{
						Type:     "thinking",
						Thinking: reasoning,
					})
				}
			}
		case anthropic.ThinkingBlock:
			evt.ReasoningBlocks = append(evt.ReasoningBlocks, ReasoningBlock{
				Type:      "thinking",
				Thinking:  variant.Thinking,
				Signature: variant.Signature,
			})
		case anthropic.RedactedThinkingBlock:
			evt.ReasoningBlocks = append(evt.ReasoningBlocks, ReasoningBlock{
				Type: "redacted_thinking",
				Data: variant.Data,
			})
		case anthropic.ToolUseBlock:
			tc := ToolCall{
				ID:   variant.ID,
				Name: variant.Name,
			}
			if len(variant.Input) > 0 {
				input, err := jsonnum.Object(variant.Input)
				if err != nil {
					tc.ParseError = fmt.Sprintf("invalid input JSON: %v", err)
				} else {
					tc.Input = input
				}
			}
			evt.ToolCalls = append(evt.ToolCalls, tc)
		}
	}
	if anyTextLeaked {
		evt.Content = strings.Join(cleanedTextParts, "")
	}
}

// markCutOffToolCalls flags tool calls whose arguments never became complete
// JSON. The SDK accumulator replaces such input with {}, so without this the
// tool would run with no arguments instead of reporting the truncation.
func markCutOffToolCalls(acc *anthropic.Message, rawArgs map[int64]*strings.Builder, evt *StreamEvent) {
	n := 0
	for i, block := range acc.Content {
		if block.Type != "tool_use" || n >= len(evt.ToolCalls) {
			continue
		}
		tc := &evt.ToolCalls[n]
		n++
		raw := ""
		if b := rawArgs[int64(i)]; b != nil {
			raw = b.String()
		}
		atLimit := acc.StopReason == anthropic.StopReasonMaxTokens
		// No fragments at all is a call without arguments — unless the output
		// limit was hit right after this, the last block, was opened.
		if json.Valid([]byte(raw)) || (raw == "" && (!atLimit || i != len(acc.Content)-1)) {
			continue
		}
		tc.Input = nil
		if atLimit {
			tc.ParseError = fmt.Sprintf("arguments were cut off by the output token limit (max_tokens) after %d bytes; the tool did not run. Split the work into smaller calls", len(raw))
		} else {
			tc.ParseError = fmt.Sprintf("incomplete arguments JSON: %.200s", raw)
		}
	}
}

// extractDeepSeekThinking splits a TextBlock body into clean content and
// thinking text whenever DeepSeek-style separators are present. When no
// separator appears, it returns the original text on a zero-allocation
// fast path. See spec-anthropic-deepseek-thinking-leak-fix for the full
// boundary rules.
func extractDeepSeekThinking(text string) (clean, reasoning string, hadSeparator bool) {
	if !strings.Contains(text, deepSeekThinkBegin) && !strings.Contains(text, deepSeekThinkEnd) {
		return text, "", false
	}

	var cleanB, reasoningB strings.Builder
	remaining := text
	for {
		begin := strings.Index(remaining, deepSeekThinkBegin)
		end := strings.Index(remaining, deepSeekThinkEnd)
		switch {
		case begin >= 0 && (end < 0 || begin < end):
			cleanB.WriteString(remaining[:begin])
			rest := remaining[begin+len(deepSeekThinkBegin):]
			inner, after, ok := strings.Cut(rest, deepSeekThinkEnd)
			reasoningB.WriteString(inner)
			if !ok {
				return cleanB.String(), reasoningB.String(), true
			}
			remaining = after
		case end >= 0:
			reasoningB.WriteString(remaining[:end])
			remaining = remaining[end+len(deepSeekThinkEnd):]
		default:
			cleanB.WriteString(remaining)
			return cleanB.String(), reasoningB.String(), true
		}
	}
}

// stripReasoningBlocks returns a copy of msgs with every thinking /
// redacted_thinking block removed (Story 79.3 AC3 fallback when drop_block
// cannot be sent). The caller's slice and its ReasoningBlocks backing arrays
// are never written — they are shared with the process context (same red
// line as Story 71.2 AC4). Non-Anthropic block types are kept.
func stripReasoningBlocks(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if len(out[i].ReasoningBlocks) == 0 {
			continue
		}
		var kept []ReasoningBlock
		for _, rb := range out[i].ReasoningBlocks {
			if rb.Type != "thinking" && rb.Type != "redacted_thinking" {
				kept = append(kept, rb)
			}
		}
		out[i].ReasoningBlocks = kept
	}
	return out
}

// countPrefixBindingDrops counts input_transformations entries whose reason is
// prefix_binding_mismatch in a raw Message JSON (present only when the
// thinking-binding beta header was sent). Unknown types/reasons are ignored,
// per the official guidance. Story 79.3 AC5.
func countPrefixBindingDrops(raw string) int {
	if raw == "" || !strings.Contains(raw, "input_transformations") {
		return 0
	}
	var v struct {
		InputTransformations []struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		} `json:"input_transformations"`
	}
	if json.Unmarshal([]byte(raw), &v) != nil {
		return 0
	}
	n := 0
	for _, e := range v.InputTransformations {
		if e.Reason == "prefix_binding_mismatch" {
			n++
		}
	}
	return n
}
