package llm

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"math"
	mathrand "math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genai"
)

var (
	_ LLMDriver         = (*GeminiDriver)(nil)
	_ ToolCallingDriver = (*GeminiDriver)(nil)
	_ HealthChecker     = (*GeminiDriver)(nil)
)

// GeminiDriver implements LLMDriver, ToolCallingDriver, and HealthChecker
// using the official google.golang.org/genai SDK.
type GeminiDriver struct {
	name           string
	apiKey         string
	defaultModel   string
	defaultTimeout time.Duration
	thinkingBudget int
	thinkingLevel  string
	httpClient     *http.Client
	baseURL        string
	maxTokens      int
	missingKey     missingKeyEnv
}

// GeminiOption configures a GeminiDriver.
type GeminiOption func(*geminiDriverConfig)

type geminiDriverConfig struct {
	model          string
	timeout        time.Duration
	apiKey         string
	thinkingBudget int
	thinkingLevel  string
	httpClient     *http.Client
	baseURL        string
	maxTokens      int
	missingKey     missingKeyEnv
}

func WithGeminiModel(model string) GeminiOption {
	return func(c *geminiDriverConfig) { c.model = model }
}

func WithGeminiTimeout(d time.Duration) GeminiOption {
	return func(c *geminiDriverConfig) { c.timeout = d }
}

func WithGeminiAPIKey(key string) GeminiOption {
	return func(c *geminiDriverConfig) { c.apiKey = key }
}

// WithGeminiMissingKeyEnv marks the driver as configured with an api_key_env
// that is not set: requests fail with ErrAuth instead of being sent.
func WithGeminiMissingKeyEnv(env string) GeminiOption {
	return func(c *geminiDriverConfig) { c.missingKey = missingKeyEnv(env) }
}

func WithGeminiThinkingBudget(budget int) GeminiOption {
	return func(c *geminiDriverConfig) { c.thinkingBudget = budget }
}

// WithGeminiThinkingLevel sets ThinkingConfig.ThinkingLevel (migration target
// replacing thinking_budget for Gemini 3). When set it takes priority and the
// budget is NOT sent — Gemini 3 rejects requests carrying both level and budget
// (mutually exclusive). ThinkingLevel is an open string type whose Gemini enums
// are UPPERCASE (MINIMAL/LOW/MEDIUM/HIGH); the value is passed through verbatim,
// so a gemini provider must configure uppercase. Empty = unset.
func WithGeminiThinkingLevel(level string) GeminiOption {
	return func(c *geminiDriverConfig) { c.thinkingLevel = level }
}

// WithGeminiHTTPClient injects a custom *http.Client into ClientConfig.HTTPClient
// (Story 56.2 AC#10 注入口）。两个用途：
//
//  1. 测试 — httptest.NewServer 的 client 经此注入，无需起真网；
//  2. 生产 — 56.2 dev 接线后，gemini driver 用包了「捕获 RoundTripper」的
//     client 在 HTTP 层 tee 真实请求字节与原始 SSE 响应字节流（裁决 2）。
func WithGeminiHTTPClient(client *http.Client) GeminiOption {
	return func(c *geminiDriverConfig) { c.httpClient = client }
}

// WithGeminiBaseURL overrides the default Gemini base URL (scheme and host,
// without the API version, which the SDK appends).
func WithGeminiBaseURL(baseURL string) GeminiOption {
	return func(c *geminiDriverConfig) { c.baseURL = baseURL }
}

// WithGeminiMaxTokens sets the default maxOutputTokens for requests without one.
func WithGeminiMaxTokens(n int) GeminiOption {
	return func(c *geminiDriverConfig) { c.maxTokens = n }
}

// geminiNoKey is sent to a third-party base_url configured without api_key_env.
// An empty key would make the SDK pick up GEMINI_API_KEY / GOOGLE_API_KEY.
const geminiNoKey = "no-api-key"

// NewGeminiDriver creates a new driver backed by the official genai SDK.
func NewGeminiDriver(name string, opts ...GeminiOption) *GeminiDriver {
	cfg := geminiDriverConfig{timeout: DefaultTimeout}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.apiKey == "" && thirdPartyBaseURL(cfg.baseURL, "generativelanguage.googleapis.com") {
		cfg.apiKey = geminiNoKey
	}
	return &GeminiDriver{
		name:           name,
		apiKey:         cfg.apiKey,
		defaultModel:   cfg.model,
		defaultTimeout: cfg.timeout,
		thinkingBudget: cfg.thinkingBudget,
		thinkingLevel:  cfg.thinkingLevel,
		httpClient:     cfg.httpClient,
		baseURL:        cfg.baseURL,
		maxTokens:      cfg.maxTokens,
		missingKey:     cfg.missingKey,
	}
}

func (d *GeminiDriver) newClient(ctx context.Context) (*genai.Client, error) {
	// 56.2 raw capture: 装载捕获 RoundTripper 到 ClientConfig.HTTPClient。
	// gemini SDK 是 per-Call/Stream newClient，每次构造都装上；ctx-scoped
	// sink 经 req.Context() 取，无 sink 时 RoundTrip fallback 到 base 转发。
	// nil-safe：d.httpClient 未注入也走 default transport（生产场景）。
	httpClient := wrapHTTPClientWithCapture(d.httpClient)
	httpClient.Transport = &geminiRetryTransport{base: httpClient.Transport}
	cfg := &genai.ClientConfig{
		APIKey:     d.apiKey,
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: httpClient,
	}
	if d.baseURL != "" {
		cfg.HTTPOptions = genai.HTTPOptions{BaseURL: d.baseURL}
	}
	return genai.NewClient(ctx, cfg)
}

func (d *GeminiDriver) Info() DriverInfo {
	return DriverInfo{
		Name:            d.name,
		Provider:        d.name,
		DefaultModel:    d.defaultModel,
		DriverType:      DriverGemini,
		ReasoningEffort: d.thinkingLevel,
	}
}

// HealthCheck performs a lightweight model listing.
func (d *GeminiDriver) HealthCheck(ctx context.Context) error {
	if err := d.missingKey.err(d.name); err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	client, err := d.newClient(ctx)
	if err != nil {
		return fmt.Errorf("health check: create client: %w", err)
	}
	_, err = client.Models.List(ctx, &genai.ListModelsConfig{PageSize: 1})
	if err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	return nil
}

// resolveModel returns the request model or falls back to the driver default.
func (d *GeminiDriver) resolveModel(req LLMRequest) string {
	if req.Model != "" {
		return req.Model
	}
	return d.defaultModel
}

// resolveThinkingLevel returns the per-request reasoning effort override, or the
// driver instance default (d.thinkingLevel) when the request leaves it empty.
// Value is passed through verbatim (note: Gemini enums are UPPERCASE; no
// validation/mapping/case normalization). Mirrors resolveModel.
func (d *GeminiDriver) resolveThinkingLevel(req LLMRequest) string {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return d.thinkingLevel
}

// buildConfig builds a GenerateContentConfig from the request.
func (d *GeminiDriver) buildConfig(req LLMRequest, tools []ToolDef) *genai.GenerateContentConfig {
	cfg := &genai.GenerateContentConfig{}

	if req.SystemPrompt != "" {
		cfg.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: req.SystemPrompt}},
		}
	}
	if n := cmp.Or(max(req.MaxTokens, 0), d.maxTokens); n > 0 {
		cfg.MaxOutputTokens = int32(min(n, math.MaxInt32))
	}
	if req.Temperature != nil {
		t := float32(*req.Temperature)
		cfg.Temperature = &t
	}
	// Reasoning effort (migration target): ThinkingLevel takes priority when set.
	// Gemini 3 rejects requests carrying BOTH thinking_level and thinking_budget
	// (mutually exclusive) → when level is set the budget is intentionally NOT
	// sent. The budget path is RETAINED for Gemini ≤2.5. ThinkingLevel is an open
	// string type → passed through verbatim (note: Gemini enums are UPPERCASE).
	switch level := d.resolveThinkingLevel(req); {
	case level != "":
		cfg.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: true,
			ThinkingLevel:   genai.ThinkingLevel(level),
		}
	case d.thinkingBudget > 0:
		budget := int32(d.thinkingBudget)
		cfg.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: true,
			ThinkingBudget:  &budget,
		}
	}
	if len(tools) > 0 {
		cfg.Tools = []*genai.Tool{{
			FunctionDeclarations: convertToolDefsToGenai(tools),
		}}
	}
	return cfg
}

func convertToolDefsToGenai(tools []ToolDef) []*genai.FunctionDeclaration {
	decls := make([]*genai.FunctionDeclaration, len(tools))
	for i, td := range tools {
		decl := &genai.FunctionDeclaration{
			Name:        td.Name,
			Description: td.Description,
		}
		// Only set ParametersJsonSchema when Parameters is non-nil and non-empty.
		// A nil map assigned to `any` creates a non-nil interface that serializes as
		// JSON null rather than being omitted, causing Gemini API to return HTTP 400.
		if len(td.Parameters) > 0 {
			decl.ParametersJsonSchema = td.Parameters
		}
		decls[i] = decl
	}
	return decls
}

// buildContents converts LLMRequest messages into []*genai.Content.
func (d *GeminiDriver) buildContents(req LLMRequest) []*genai.Content {
	var contents []*genai.Content

	if len(req.Messages) == 0 {
		if req.Intent != "" {
			contents = append(contents, &genai.Content{
				Role:  "user",
				Parts: []*genai.Part{{Text: req.Intent}},
			})
		}
		return contents
	}

	// Pre-scan: build ToolCallID → function name map from assistant messages.
	nameByID := make(map[string]string)
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				nameByID[tc.ID] = tc.Name
			}
		}
	}

	for i, m := range req.Messages {
		c := convertMsgToGenai(m, nameByID)
		if c == nil {
			continue
		}
		// The results of one round of calls belong in a single turn: Gemini
		// wants as many function responses there as there were calls.
		if m.Role == "tool" && i > 0 && req.Messages[i-1].Role == "tool" && len(contents) > 0 {
			last := contents[len(contents)-1]
			last.Parts = append(last.Parts, c.Parts...)
			continue
		}
		contents = append(contents, c)
	}
	if geminiRequiresSignatures(d.resolveModel(req)) {
		signForeignCalls(contents)
	}
	return contents
}

// geminiCallSignature is the ReasoningBlock type that archives the
// thoughtSignature of a functionCall part: Data holds the call ID. No other
// driver reads this type.
const geminiCallSignature = "thought_call"

// geminiLocalCallID prefixes IDs this driver made up for calls the API returned
// without one. They pair results with calls inside rnix and never go back on
// the wire, so replayed parts stay as the model produced them.
const geminiLocalCallID = "rnix-gemini-"

// convertGeminiCall turns a functionCall part into a ToolCall plus the block
// archiving its signature, if it has one.
func convertGeminiCall(part *genai.Part) (ToolCall, []ReasoningBlock) {
	fc := part.FunctionCall
	id := fc.ID
	if id == "" {
		id = geminiLocalCallID + rand.Text()
	}
	tc := ToolCall{ID: id, Name: fc.Name, Input: fc.Args}
	if len(part.ThoughtSignature) == 0 {
		return tc, nil
	}
	return tc, []ReasoningBlock{{Type: geminiCallSignature, Data: id, ThoughtSignature: part.ThoughtSignature}}
}

func geminiWireCallID(id string) string {
	if strings.HasPrefix(id, geminiLocalCallID) {
		return ""
	}
	return id
}

var geminiMajorRe = regexp.MustCompile(`gemini-(\d+)`)

// geminiRequiresSignatures reports whether the model rejects unsigned function
// calls with a 400 (Gemini 3 and later).
func geminiRequiresSignatures(model string) bool {
	m := geminiMajorRe.FindStringSubmatch(model)
	if m == nil {
		return false
	}
	major, err := strconv.Atoi(m[1])
	return err == nil && major >= 3
}

// geminiSkipSignature is Google's documented stand-in for calls that Gemini did
// not produce. The REST value is the literal text "skip_thought_signature_validator"
// in a base64 field, so the bytes are its decoding (gemini-cli sends the same).
var geminiSkipSignature = func() []byte {
	b, err := base64.URLEncoding.DecodeString("skip_thought_signature_validator")
	if err != nil {
		panic(err)
	}
	return b
}()

// signForeignCalls marks unsigned calls from another provider (fallback, model
// switch) or from sessions saved before signatures were kept. Only the first
// call of each step in the current turn is validated by the API.
func signForeignCalls(contents []*genai.Content) {
	for _, c := range slices.Backward(contents) {
		for _, p := range c.Parts {
			if c.Role == "user" && p.FunctionResponse == nil {
				return // start of the current turn
			}
			if p.FunctionCall != nil {
				if len(p.ThoughtSignature) == 0 {
					p.ThoughtSignature = geminiSkipSignature
				}
				break
			}
		}
	}
}

func convertMsgToGenai(m Message, nameByID map[string]string) *genai.Content {
	switch m.Role {
	case "user":
		return &genai.Content{
			Role:  "user",
			Parts: []*genai.Part{{Text: m.Content}},
		}
	case "assistant":
		var parts []*genai.Part
		// Echo thought parts first so Gemini receives them in their
		// original order (thought → text → function_call). Round-tripping
		// the opaque ThoughtSignature is required for thinking + function
		// calling to keep prior reasoning context across turns.
		for _, rb := range m.ReasoningBlocks {
			if rb.Type != "thought" {
				continue // skip Anthropic-style blocks; not consumed by Gemini
			}
			if rb.Thinking == "" && len(rb.ThoughtSignature) == 0 {
				continue
			}
			parts = append(parts, &genai.Part{
				Text:             rb.Thinking,
				Thought:          true,
				ThoughtSignature: rb.ThoughtSignature,
			})
		}
		if len(m.ToolCalls) > 0 {
			if m.Content != "" {
				parts = append(parts, &genai.Part{Text: m.Content})
			}
			signatures := make(map[string][]byte)
			for _, rb := range m.ReasoningBlocks {
				if rb.Type == geminiCallSignature {
					signatures[rb.Data] = rb.ThoughtSignature
				}
			}
			for _, tc := range m.ToolCalls {
				parts = append(parts, &genai.Part{
					ThoughtSignature: signatures[tc.ID],
					FunctionCall: &genai.FunctionCall{
						ID:   geminiWireCallID(tc.ID),
						Name: tc.Name,
						Args: tc.Input,
					},
				})
			}
			return &genai.Content{Role: "model", Parts: parts}
		}
		if m.Content != "" {
			parts = append(parts, &genai.Part{Text: m.Content})
		}
		if len(parts) == 0 {
			parts = []*genai.Part{{Text: ""}}
		}
		return &genai.Content{Role: "model", Parts: parts}
	case "tool":
		name := nameByID[m.ToolCallID]
		if name == "" {
			name = m.ToolCallID // fallback when name is unavailable
		}
		return &genai.Content{
			Role: "user",
			Parts: []*genai.Part{{
				FunctionResponse: &genai.FunctionResponse{
					ID:       geminiWireCallID(m.ToolCallID),
					Name:     name,
					Response: map[string]any{"result": m.Content},
				},
			}},
		}
	default:
		return &genai.Content{
			Role:  "user",
			Parts: []*genai.Part{{Text: m.Content}},
		}
	}
}

// extractResponse converts a GenerateContentResponse into an LLMResponse.
func extractResponse(resp *genai.GenerateContentResponse) *LLMResponse {
	out := &LLMResponse{}
	if resp.UsageMetadata != nil {
		out.InputTokens = int(resp.UsageMetadata.PromptTokenCount)
		out.OutputTokens = int(resp.UsageMetadata.CandidatesTokenCount)
		out.CachedInputTokens = int(resp.UsageMetadata.CachedContentTokenCount)
		// Story 79.6: thoughts are treated as separate from candidates, so NOT
		// part of OutputTokens here (unlike OpenAI / Anthropic). Inferred from
		// the Interactions API docs (thought tokens a separate additive bucket);
		// not verbatim documented for generateContent's usageMetadata.
		out.ReasoningTokens = int(resp.UsageMetadata.ThoughtsTokenCount)
		out.TokensUsed = int(resp.UsageMetadata.TotalTokenCount)
	}
	// Story 79.2: read FinishReason BEFORE the Content == nil guard — safety
	// refusals (SAFETY, PROHIBITED_CONTENT, ...) arrive with no content at all,
	// so reading it later would drop exactly the case that most needs recording.
	if len(resp.Candidates) > 0 {
		out.StopReason = string(resp.Candidates[0].FinishReason)
	}
	// A blocked prompt gets no candidates, only this reason.
	if out.StopReason == "" && resp.PromptFeedback != nil {
		out.StopReason = string(resp.PromptFeedback.BlockReason)
	}
	if len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil {
		return out
	}

	var textParts, thoughtParts []string
	for _, part := range resp.Candidates[0].Content.Parts {
		switch {
		case part.FunctionCall != nil:
			tc, sig := convertGeminiCall(part)
			out.ToolCalls = append(out.ToolCalls, tc)
			out.ReasoningBlocks = append(out.ReasoningBlocks, sig...)
		case part.Thought:
			thoughtParts = append(thoughtParts, part.Text)
			// Persist the thought block verbatim including its opaque
			// signature: Gemini 2.5+ requires echoing thoughtSignature on
			// subsequent turns when function calling is involved or the
			// model loses prior reasoning context.
			out.ReasoningBlocks = append(out.ReasoningBlocks, ReasoningBlock{
				Type:             "thought",
				Thinking:         part.Text,
				ThoughtSignature: part.ThoughtSignature,
			})
		case part.Text != "":
			textParts = append(textParts, part.Text)
		}
	}
	out.Content = strings.Join(textParts, "")
	out.Reasoning = strings.Join(thoughtParts, "")
	return out
}

// --- Call / CallWithTools ---

func (d *GeminiDriver) callInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client, err := d.newClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("gemini [%s]: create client: %w", d.name, err)
	}

	resp, err := client.Models.GenerateContent(
		ctx,
		d.resolveModel(req),
		d.buildContents(req),
		d.buildConfig(req, tools),
	)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, NewLLMError(d.name, 0, ErrTimeout)
		}
		return nil, d.classifyError(err)
	}
	return extractResponse(resp), nil
}

func (d *GeminiDriver) Call(ctx context.Context, req LLMRequest) (*LLMResponse, error) {
	return d.callInternal(ctx, req, nil)
}

func (d *GeminiDriver) CallWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	return d.callInternal(ctx, req, tools)
}

// --- Stream / StreamWithTools ---

func (d *GeminiDriver) streamInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	// Timeout applies as an idle timeout on the stream iterator (see streamtimeout.go).
	parent := ctx
	ctx, idle, cancel := NewIdleTimer(parent, timeout)

	client, err := d.newClient(ctx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("gemini [%s]: create client: %w", d.name, err)
	}

	ch := make(chan StreamEvent, streamChanBuffer)

	go func() {
		defer close(ch)
		defer cancel()

		var (
			inputTokens       int
			outputTokens      int
			cachedInputTokens int
			reasoningTokens   int
			totalTokens       int
			toolCalls         []ToolCall
			reasoningBlocks   []ReasoningBlock
			stopReason        string
		)

		for resp, err := range client.Models.GenerateContentStream(
			ctx,
			d.resolveModel(req),
			d.buildContents(req),
			d.buildConfig(req, tools),
		) {
			idle.Reset()
			if err != nil {
				sendFinal(parent, ch, StreamEvent{Type: "error", Err: streamEndError(ctx, d.name, err, d.classifyError)})
				return
			}

			if resp.UsageMetadata != nil {
				inputTokens = int(resp.UsageMetadata.PromptTokenCount)
				outputTokens = int(resp.UsageMetadata.CandidatesTokenCount)
				cachedInputTokens = int(resp.UsageMetadata.CachedContentTokenCount)
				reasoningTokens = int(resp.UsageMetadata.ThoughtsTokenCount)
				totalTokens = int(resp.UsageMetadata.TotalTokenCount)
			}

			// Story 79.2: last non-empty FinishReason wins; read before the
			// Content == nil guard (content-less safety refusals).
			if len(resp.Candidates) > 0 && resp.Candidates[0].FinishReason != "" {
				stopReason = string(resp.Candidates[0].FinishReason)
			}
			// A blocked prompt gets no candidates, only this reason.
			if stopReason == "" && resp.PromptFeedback != nil {
				stopReason = string(resp.PromptFeedback.BlockReason)
			}
			if len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil {
				continue
			}

			for _, part := range resp.Candidates[0].Content.Parts {
				switch {
				case part.FunctionCall != nil:
					tc, sig := convertGeminiCall(part)
					toolCalls = append(toolCalls, tc)
					reasoningBlocks = append(reasoningBlocks, sig...)
				case part.Thought && part.Text != "":
					// Buffer the thought block (text + opaque signature)
					// so the done event can carry it for round-trip — the
					// streaming "reasoning" event is best-effort UI text
					// and cannot transport []byte signatures.
					reasoningBlocks = append(reasoningBlocks, ReasoningBlock{
						Type:             "thought",
						Thinking:         part.Text,
						ThoughtSignature: part.ThoughtSignature,
					})
					select {
					case ch <- StreamEvent{Type: "reasoning", Content: part.Text}:
					case <-ctx.Done():
						return
					}
				case part.Thought && len(part.ThoughtSignature) > 0:
					// Signature-only thought parts (no text) still need
					// to round-trip — Gemini sometimes emits the signature
					// on a separate part from the thought text.
					reasoningBlocks = append(reasoningBlocks, ReasoningBlock{
						Type:             "thought",
						ThoughtSignature: part.ThoughtSignature,
					})
				case !part.Thought && part.Text != "":
					select {
					case ch <- StreamEvent{Type: "content", Content: part.Text}:
					case <-ctx.Done():
						return
					}
				}
			}
		}

		if IsStreamTimeout(ctx) {
			sendFinal(parent, ch, StreamEvent{Type: "error", Err: NewLLMError(d.name, 0, ErrTimeout)})
			return
		}
		if stopReason == "" {
			sendFinal(parent, ch, StreamEvent{Type: "error", Err: errNoStopReason(d.name)})
			return
		}

		evt := StreamEvent{
			Type:              "done",
			TokensUsed:        totalTokens,
			InputTokens:       inputTokens,
			OutputTokens:      outputTokens,
			CachedInputTokens: cachedInputTokens,
			ReasoningTokens:   reasoningTokens,
			ToolCalls:         toolCalls,
			ReasoningBlocks:   reasoningBlocks,
			StopReason:        stopReason,
		}
		sendFinal(parent, ch, evt)
	}()

	return ch, nil
}

func (d *GeminiDriver) Stream(ctx context.Context, req LLMRequest) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, nil)
}

func (d *GeminiDriver) StreamWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, tools)
}

// --- Retries ---

const geminiMaxRetries = 2

// geminiRetryDelay is the wait before retry n (0-based): 0.5s, 1s, with up to
// 25% taken off, like the OpenAI and Anthropic SDKs. A variable for tests.
var geminiRetryDelay = func(n int) time.Duration {
	d := 500 * time.Millisecond << n
	return d - time.Duration(mathrand.Int64N(int64(d/4)))
}

// geminiRetryTransport retries 5xx responses and transport errors: the genai SDK
// has no retries of its own, and callers outside the kernel's reasoning loop
// (compact, intent) have no other protection. 429 and 503 go to the kernel at
// once, as with the other HTTP drivers.
type geminiRetryTransport struct{ base http.RoundTripper }

func (t *geminiRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for n := 0; ; n++ {
		attempt := req
		if n > 0 {
			attempt = req.Clone(req.Context())
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				attempt.Body = body
			}
		}
		resp, err := t.base.RoundTrip(attempt)
		retry := err != nil
		if err == nil {
			switch resp.StatusCode {
			case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout:
				retry = true
			}
		}
		replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
		if !retry || !replayable || n >= geminiMaxRetries || req.Context().Err() != nil {
			return resp, err
		}
		timer := time.NewTimer(geminiRetryDelay(n))
		select {
		case <-timer.C:
		case <-req.Context().Done():
			timer.Stop()
			return resp, err
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
	}
}

// --- Error classification ---

// classifyError maps genai SDK errors into rnix LLMError types.
// The SDK returns genai.APIError (value type) with a Code field.
func (d *GeminiDriver) classifyError(err error) error {
	if apiErr, ok := errors.AsType[genai.APIError](err); ok {
		msg := apiErr.Message
		if msg == "" {
			msg = err.Error()
		}
		// The SDK drops the response headers, so the wait comes from the
		// structured details or else from the message text.
		info := parseGeminiErrorDetails(apiErr.Details)
		retryAfter, resetAt, source, _ := resolveRateLimitWait(nil, msg, time.Now())
		if info.retryDelay > 0 {
			retryAfter, resetAt, source = info.retryDelay, time.Time{}, "body"
		}
		if info.invalidKey { // reported as 400
			return NewLLMError(d.name, apiErr.Code, fmt.Errorf("%s: %w", msg, ErrAuth))
		}
		switch apiErr.Code {
		case 401, 403:
			return NewLLMError(d.name, apiErr.Code, fmt.Errorf("%s: %w", msg, ErrAuth))
		case 413:
			return NewLLMError(d.name, 413, fmt.Errorf("%s: %w", msg, ErrContextLength))
		case 429:
			if info.dailyQuota {
				// retryDelay, if any, is for the per-minute limit.
				return NewLLMError(d.name, 429, NewRateLimitErrorWithWait(KindQuota, msg, 0, nextGeminiQuotaReset(time.Now()), "body"))
			}
			// Story 73.1 / AC4: body-evidence split on the message.
			return NewLLMError(d.name, 429, NewRateLimitErrorWithWait(classifyRateLimitBody(msg, ""), msg, retryAfter, resetAt, source))
		case 529, 503:
			// Story 73.1 / AC3.
			return NewLLMError(d.name, apiErr.Code, NewRateLimitErrorWithWait(KindOverload, msg, retryAfter, resetAt, source))
		case 404:
			return NewLLMError(d.name, 404, fmt.Errorf("%s: %w", msg, ErrModelNotFound))
		case 400:
			if isContextLengthMessage(msg) {
				return NewLLMError(d.name, 400, fmt.Errorf("%s: %w", msg, ErrContextLength))
			}
			return NewLLMError(d.name, 400, fmt.Errorf("%s", msg))
		default:
			if apiErr.Code > 0 {
				return NewLLMError(d.name, apiErr.Code, fmt.Errorf("%s", msg))
			}
		}
	}
	// Log unexpected error shapes to aid debugging.
	log.Printf("[llm] gemini [%s]: unclassified error type %T: %v", d.name, err, err)
	return fmt.Errorf("gemini [%s]: %w", d.name, err)
}

// geminiErrorInfo is what the driver uses of the google.rpc error details.
type geminiErrorInfo struct {
	dailyQuota bool
	invalidKey bool
	retryDelay time.Duration
}

func parseGeminiErrorDetails(details []map[string]any) geminiErrorInfo {
	var info geminiErrorInfo
	for _, d := range details {
		kind, _ := d["@type"].(string)
		switch strings.TrimPrefix(kind, "type.googleapis.com/google.rpc.") {
		case "QuotaFailure":
			violations, _ := d["violations"].([]any)
			for _, v := range violations {
				m, _ := v.(map[string]any)
				id, _ := m["quotaId"].(string)
				if strings.Contains(id, "PerDay") || strings.Contains(id, "Daily") {
					info.dailyQuota = true
				}
			}
		case "RetryInfo":
			delay, _ := d["retryDelay"].(string)
			if wait, err := time.ParseDuration(delay); err == nil {
				info.retryDelay = wait
			}
		case "ErrorInfo":
			info.invalidKey = d["reason"] == "API_KEY_INVALID"
		}
	}
	return info
}

// nextGeminiQuotaReset returns the next midnight Pacific time, when daily quotas
// reset (ai.google.dev/gemini-api/docs/rate-limits), or zero without zone data.
func nextGeminiQuotaReset(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.Time{}
	}
	y, m, day := now.In(loc).Date()
	return time.Date(y, m, day+1, 0, 0, 0, 0, loc)
}
