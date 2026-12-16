package llm

// Story 79.5a: pure conversion layer between rnix's LLMRequest / LLMResponse /
// StreamEvent and the OpenAI Responses API shapes.
//
// This file must stay transport-free: no client, no auth, no endpoint, no
// reference to OpenAIResponsesDriver. Epic 78 (native Codex subscription) is
// planned to reuse it behind an OAuth transport; see
// _bmad-output/planning-artifacts/research/openai-responses-driver-spike.md.
//
// State model: stateless. Every request carries the full history; rnix's own
// history is the source of truth (compact / erasure / resume / fallback all
// rewrite it), so previous_response_id is never used and store=false is sent
// explicitly by the driver (the API default is true).

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

// ResponsesSummaryOff is the one reserved value of reasoning_summary: send no
// reasoning.summary field. Every other value is passed through verbatim.
const ResponsesSummaryOff = "off"

// responsesDefaultSummary is used when reasoning_summary is unset (D3): without
// a summary, Responses reasoning is fully invisible.
const responsesDefaultSummary = "auto"

// ResponsesItemBlockType marks a ReasoningBlock that archives one Responses
// output item verbatim (Story 79.5b, spike D1 option A): Data holds the item's
// raw JSON, Thinking the reasoning summary (reasoning items only), Signature
// the model the request asked for (see replayResponsesItems). Every other
// driver selects reasoning blocks by a Type whitelist, so these never leak
// into another protocol on fallback.
const ResponsesItemBlockType = "openai_item"

// responsesReplaySkipTypes lists output item types that must not be echoed
// back. Empty by design ("preserve every item"); the single switch to flip if
// the API ever starts rejecting a replayed item type.
var responsesReplaySkipTypes = map[string]bool{}

// responsesItemBlocks archives every output item in its original order.
func responsesItemBlocks(output []responses.ResponseOutputItemUnion, model string) []ReasoningBlock {
	var blocks []ReasoningBlock
	for _, item := range output {
		raw := item.RawJSON()
		if raw == "" {
			// Never marshal the union struct as a stand-in: it is not the
			// provider's bytes. An item we cannot archive verbatim is skipped.
			continue
		}
		rb := ReasoningBlock{Type: ResponsesItemBlockType, Data: raw, Signature: model}
		if item.Type == "reasoning" {
			var parts []string
			for _, s := range item.AsReasoning().Summary {
				if s.Text != "" {
					parts = append(parts, s.Text)
				}
			}
			rb.Thinking = strings.Join(parts, "\n\n")
		}
		blocks = append(blocks, rb)
	}
	return blocks
}

func hasResponsesItems(m Message) bool {
	for _, rb := range m.ReasoningBlocks {
		if rb.Type == ResponsesItemBlockType {
			return true
		}
	}
	return false
}

// replayResponsesItems echoes an archived assistant turn verbatim and in
// order. function_call items defer to rnix's ToolCalls: arguments the kernel
// changed overwrite the archived ones, and ToolCalls missing from the archive
// are appended. The archived message item already carries the text, so
// Content is not re-sent.
//
// ok=false means the archive cannot be replayed safely and the caller must
// rebuild the turn from Content + ToolCalls: an archived call the kernel no
// longer holds would otherwise leave a reasoning item with nothing after it.
// (Nothing in context/ or the resume paths edits ToolCalls today, so this is
// a guard, not a live path.)
//
// The archive is also refused (ok=false) when it was produced for a different
// model than this request's: persisted reasoning is only reusable within a
// model family, and the API validates reasoning/function_call item pairing,
// so stale ids are not echoed across models (Pi drops fc_ ids for the same
// reason). Requested model names are compared, not the response's dated
// snapshot name.
//
// A reasoning item without encrypted_content also refuses the archive: under
// store:false the server keeps nothing to resolve its rs_ id against, and
// skipping only that item would still echo the following function_call with
// its archived fc_ id, unpaired.
func replayResponsesItems(m Message, model string) (responses.ResponseInputParam, bool) {
	byID := make(map[string]ToolCall, len(m.ToolCalls))
	for _, tc := range m.ToolCalls {
		byID[tc.ID] = tc
	}
	type archivedItem struct {
		raw  string
		Type string `json:"type"`
		// function_call
		CallID    string `json:"call_id"`
		Arguments string `json:"arguments"`
		// reasoning
		EncryptedContent string `json:"encrypted_content"`
	}
	var archive []archivedItem
	for _, rb := range m.ReasoningBlocks {
		if rb.Type != ResponsesItemBlockType || rb.Data == "" {
			continue
		}
		if rb.Signature != "" && model != "" && rb.Signature != model {
			return nil, false
		}
		var it archivedItem
		if json.Unmarshal([]byte(rb.Data), &it) != nil {
			return nil, false
		}
		if it.Type == "function_call" {
			if _, ok := byID[it.CallID]; !ok {
				return nil, false
			}
		}
		if it.Type == "reasoning" && it.EncryptedContent == "" {
			return nil, false
		}
		it.raw = rb.Data
		archive = append(archive, it)
	}
	used := make(map[string]bool, len(m.ToolCalls))
	var items responses.ResponseInputParam
	for _, it := range archive {
		if responsesReplaySkipTypes[it.Type] {
			continue
		}
		raw := it.raw
		if it.Type == "function_call" {
			if used[it.CallID] {
				continue
			}
			used[it.CallID] = true
			raw = withToolCallArguments(raw, it.Arguments, byID[it.CallID])
		}
		items = append(items, param.Override[responses.ResponseInputItemUnionParam](json.RawMessage(raw)))
	}
	for _, tc := range m.ToolCalls {
		if !used[tc.ID] {
			items = append(items, responsesFunctionCallItem(tc))
		}
	}
	return items, true
}

// withToolCallArguments keeps the archived bytes unless rnix's arguments
// differ semantically, in which case only "arguments" is rewritten.
func withToolCallArguments(raw, archivedArgs string, tc ToolCall) string {
	// An unparseable archived argument string always yields to rnix's
	// ToolCalls (context.ToolCall carries no ParseError, so a malformed call
	// comes back from the kernel with empty Input and is re-sent as "{}").
	var archived map[string]any
	if archivedArgs != "" && json.Unmarshal([]byte(archivedArgs), &archived) != nil {
		archived = nil
	} else if len(archived) == 0 && len(tc.Input) == 0 {
		return raw // {} vs nil: same empty argument set
	} else if reflect.DeepEqual(archived, tc.Input) {
		return raw
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return raw
	}
	args, _ := json.Marshal(responsesArguments(tc))
	obj["arguments"] = args
	b, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return string(b)
}

func responsesArguments(tc ToolCall) string {
	args, err := json.Marshal(tc.Input)
	if err != nil || tc.Input == nil {
		return "{}"
	}
	return string(args)
}

func responsesFunctionCallItem(tc ToolCall) responses.ResponseInputItemUnionParam {
	return responses.ResponseInputItemParamOfFunctionCall(responsesArguments(tc), tc.ID, tc.Name)
}

// responsesInput converts the request history into Responses instructions and
// input items.
//
// Assistant tool calls become function_call items and RoleTool messages become
// function_call_output items, keyed by call_id (ToolCall.ID is the call_id,
// never the item id). An assistant turn archived as openai_item blocks is
// replayed verbatim and in order (Story 79.5b); one without (history from
// another provider, older sessions) is rebuilt from Content + ToolCalls.
func responsesInput(req LLMRequest, model string) (string, responses.ResponseInputParam) {
	var items responses.ResponseInputParam
	if len(req.Messages) == 0 {
		if req.Intent != "" {
			items = append(items, responses.ResponseInputItemParamOfMessage(req.Intent, responses.EasyInputMessageRoleUser))
		}
		return req.SystemPrompt, items
	}
	// Mirror the Chat Completions driver: when the history already opens with
	// a system message, SystemPrompt is not sent a second time.
	instructions := req.SystemPrompt
	if req.Messages[0].Role == "system" {
		instructions = ""
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			out := responses.ResponseInputItemParamOfFunctionCallOutput(m.Content)
			out.OfFunctionCallOutput.CallID = param.NewOpt(m.ToolCallID)
			items = append(items, out)
		case "assistant":
			if hasResponsesItems(m) {
				if replay, ok := replayResponsesItems(m, model); ok {
					items = append(items, replay...)
					continue
				}
			}
			if m.Content != "" {
				items = append(items, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleAssistant))
			}
			for _, tc := range m.ToolCalls {
				items = append(items, responsesFunctionCallItem(tc))
			}
		case "system":
			items = append(items, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleSystem))
		case "developer":
			items = append(items, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleDeveloper))
		default:
			items = append(items, responses.ResponseInputItemParamOfMessage(m.Content, responses.EasyInputMessageRoleUser))
		}
	}
	return instructions, items
}

// responsesOptions is the transport-independent request shaping.
type responsesOptions struct {
	Model           string
	MaxOutputTokens int
	Effort          string // passthrough (Epic 55); "" = omit
	Summary         string // "" = default auto; ResponsesSummaryOff = omit
}

// buildResponsesParams assembles the request body. store=false is always set
// explicitly; truncation and previous_response_id are never sent. Encrypted
// reasoning is requested explicitly: the API includes it by default in
// stateless mode, but compatible endpoints may not.
func buildResponsesParams(req LLMRequest, o responsesOptions, tools []ToolDef) responses.ResponseNewParams {
	instructions, items := responsesInput(req, o.Model)
	p := responses.ResponseNewParams{
		Model:   shared.ResponsesModel(o.Model),
		Input:   responses.ResponseNewParamsInputUnion{OfInputItemList: items},
		Store:   param.NewOpt(false),
		Include: []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent},
		Tools:   responsesTools(tools),
	}
	if instructions != "" {
		p.Instructions = param.NewOpt(instructions)
	}
	if req.Temperature != nil {
		p.Temperature = param.NewOpt(*req.Temperature)
	}
	if o.MaxOutputTokens > 0 {
		p.MaxOutputTokens = param.NewOpt(int64(o.MaxOutputTokens))
	}
	if o.Effort != "" {
		p.Reasoning.Effort = shared.ReasoningEffort(o.Effort)
	}
	switch o.Summary {
	case ResponsesSummaryOff:
	case "":
		p.Reasoning.Summary = shared.ReasoningSummary(responsesDefaultSummary)
	default:
		p.Reasoning.Summary = shared.ReasoningSummary(o.Summary)
	}
	return p
}

// responsesTools converts rnix tool definitions. strict is written explicitly
// as false: strict mode needs additionalProperties:false and every property
// required at every level, which rnix schemas do not guarantee.
func responsesTools(tools []ToolDef) []responses.ToolUnionParam {
	if len(tools) == 0 {
		return nil
	}
	out := make([]responses.ToolUnionParam, 0, len(tools))
	for _, td := range tools {
		params := td.Parameters
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		fn := &responses.FunctionToolParam{Name: td.Name, Parameters: params, Strict: param.NewOpt(false)}
		if td.Description != "" {
			fn.Description = param.NewOpt(td.Description)
		}
		out = append(out, responses.ToolUnionParam{OfFunction: fn})
	}
	return out
}

// responsesText is the answer text: output_text plus any refusal text, so a
// refusal is visible instead of an empty completed response.
func responsesText(r *responses.Response) string {
	var b strings.Builder
	for _, item := range r.Output {
		if item.Type != "message" {
			continue
		}
		for _, c := range item.AsMessage().Content {
			switch c.Type {
			case "output_text":
				b.WriteString(c.Text)
			case "refusal":
				b.WriteString(c.Refusal)
			}
		}
	}
	return b.String()
}

// responsesStopReason reports the provider value verbatim (Story 79.2): the
// status for a normal end, incomplete_details.reason for an incomplete one.
func responsesStopReason(r *responses.Response) string {
	if r.Status == responses.ResponseStatusIncomplete {
		if reason := r.IncompleteDetails.Reason; reason != "" {
			return reason
		}
	}
	return string(r.Status)
}

func responsesReasoningSummary(r *responses.Response) string {
	var parts []string
	for _, item := range r.Output {
		if item.Type != "reasoning" {
			continue
		}
		for _, s := range item.AsReasoning().Summary {
			if s.Text != "" {
				parts = append(parts, s.Text)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// responsesToolCalls extracts function_call items. ToolCall.ID is the call_id.
// Malformed argument JSON keeps a ParseError instead of executing a partial
// call (same contract as the other drivers).
func responsesToolCalls(r *responses.Response) []ToolCall {
	var calls []ToolCall
	for _, item := range r.Output {
		if item.Type != "function_call" {
			continue
		}
		fc := item.AsFunctionCall()
		tc := ToolCall{ID: fc.CallID, Name: fc.Name}
		if fc.Arguments != "" {
			var input map[string]any
			if err := json.Unmarshal([]byte(fc.Arguments), &input); err != nil {
				tc.ParseError = err.Error()
			} else {
				tc.Input = input
			}
		}
		calls = append(calls, tc)
	}
	return calls
}

// convertResponsesResponse maps a final Response into an LLMResponse.
// Unlike the Chat Completions driver, an empty Content is never back-filled
// from Reasoning: a Responses reasoning summary is not an answer.
// model is the requested model, recorded on the archived items.
func convertResponsesResponse(r *responses.Response, model string) *LLMResponse {
	resp := &LLMResponse{
		Content:         responsesText(r),
		Reasoning:       responsesReasoningSummary(r),
		ToolCalls:       responsesToolCalls(r),
		ReasoningBlocks: responsesItemBlocks(r.Output, model),
		StopReason:      responsesStopReason(r),
	}
	fillResponsesUsage(r, func(total, in, out, cached, reasoning int) {
		resp.TokensUsed, resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens = total, in, out, cached
		resp.ReasoningTokens = reasoning
	})
	return resp
}

// fillResponsesUsage reads the usage block, including output_tokens_details.
// reasoning_tokens (a subset of output_tokens; Story 79.6).
func fillResponsesUsage(r *responses.Response, set func(total, in, out, cached, reasoning int)) {
	u := r.Usage
	if u.TotalTokens == 0 && u.InputTokens == 0 && u.OutputTokens == 0 {
		return
	}
	set(int(u.TotalTokens), int(u.InputTokens), int(u.OutputTokens), int(u.InputTokensDetails.CachedTokens),
		int(u.OutputTokensDetails.ReasoningTokens))
}

// responsesQuotaCodes are terminal billing / quota error codes (OpenAI error
// codes guide: "Retrying billing, spend, or quota errors won't restore API
// access").
var responsesQuotaCodes = map[string]bool{
	"insufficient_quota":                true,
	"credit_balance_exhausted":          true,
	"organization_spend_limit_exceeded": true,
	"project_spend_limit_exceeded":      true,
	"api_key_spend_limit_exceeded":      true,
	"organization_usage_limit_exceeded": true,
}

// responsesStreamFailure maps an in-stream failure (top-level `error` event,
// response.failed, or a non-standard data line the SDK turned into a
// StreamError) to the Epic 73 trichotomy and the other rnix sentinels.
//
// The structured code decides first; the message is only a fallback for
// shapes without a code. Unmatched failures stay plain errors carrying the
// code, wrapped in ErrStreamFailed, which the kernel vetoes as permanent so
// its keyword fallback ("stream", "connection", …) cannot misread a provider
// message as transient. A stream that merely ends early is different: that
// is ErrStreamIncomplete (transient, retry allowed).
func responsesStreamFailure(name, code, message string) error {
	msg := message
	if code != "" {
		msg = fmt.Sprintf("%s (code=%s)", message, code)
	}
	lower := strings.ToLower(code + " " + message)
	switch {
	case responsesQuotaCodes[code]:
		return NewLLMError(name, 429, NewRateLimitError(KindQuota, msg))
	case code == "rate_limit_exceeded" || code == "slow_down":
		// response.failed's code enum has no quota value, so a mid-stream quota
		// failure most likely arrives under rate_limit_exceeded: split it by
		// the message, terminal-first, exactly like the HTTP 429 path.
		return NewLLMError(name, 429, NewRateLimitError(classifyRateLimitBody(message, code), msg))
	case code == "server_error" || code == "server_is_overloaded":
		return NewLLMError(name, 503, NewRateLimitError(KindOverload, msg))
	case code == "context_length_exceeded" ||
		strings.Contains(lower, "context_length") ||
		strings.Contains(lower, "maximum context length"):
		return NewLLMError(name, 400, fmt.Errorf("%s: %w", msg, ErrContextLength))
	case code == "" && containsAnyMarker(lower, rateLimitQuotaMarkers):
		return NewLLMError(name, 429, NewRateLimitError(KindQuota, msg))
	case code == "" && containsAnyMarker(lower, rateLimitThrottleMarkers):
		return NewLLMError(name, 429, NewRateLimitError(KindThrottle, msg))
	}
	return NewLLMError(name, 0, fmt.Errorf("%s: %w", msg, ErrStreamFailed))
}

// responsesStream normalizes Responses stream events into rnix StreamEvents.
// Text is provisional until a terminal event arrives; a stream that ends
// without one is an interrupted response, never a success.
type responsesStream struct {
	name     string
	model    string              // requested model, recorded on archived items
	terminal *responses.Response // response.completed / response.incomplete
	err      error               // response.failed / error event
	// sawSummary: a summary part was already streamed, so the next part gets
	// the same "\n\n" separator Call uses when joining parts.
	sawSummary bool
}

// feed consumes one event and returns the StreamEvents to forward (content /
// reasoning deltas). Unknown event types are ignored.
func (s *responsesStream) feed(ev responses.ResponseStreamEventUnion) []StreamEvent {
	switch ev.Type {
	case "response.output_text.delta", "response.refusal.delta":
		if ev.Delta != "" {
			return []StreamEvent{{Type: "content", Content: ev.Delta}}
		}
	case "response.reasoning_summary_part.added":
		if s.sawSummary {
			return []StreamEvent{{Type: "reasoning", Content: "\n\n"}}
		}
	case "response.reasoning_summary_text.delta":
		if ev.Delta != "" {
			s.sawSummary = true
			return []StreamEvent{{Type: "reasoning", Content: ev.Delta}}
		}
	case "response.completed", "response.incomplete":
		r := ev.Response
		s.terminal = &r
	case "response.failed":
		s.err = responsesStreamFailure(s.name, string(ev.Response.Error.Code), ev.Response.Error.Message)
	case "error":
		s.err = responsesStreamFailure(s.name, ev.Code, ev.Message)
	}
	return nil
}

// done reports whether a terminal event (success or failure) has arrived.
func (s *responsesStream) done() bool { return s.terminal != nil || s.err != nil }

// finish builds the final event. transportErr is the SDK stream error, if any.
func (s *responsesStream) finish(transportErr error, classify func(error) error) StreamEvent {
	if s.err != nil {
		return StreamEvent{Type: "error", Err: s.err}
	}
	// A terminal event decides the outcome; anything the transport reports
	// after it cannot turn a completed response into a failure.
	if s.terminal != nil {
		// Tool calls and archived items come from the terminal response:
		// its output is authoritative and carries complete arguments, so a
		// half-streamed argument delta is never handed out.
		evt := StreamEvent{Type: "done", StopReason: responsesStopReason(s.terminal),
			ToolCalls: responsesToolCalls(s.terminal), ReasoningBlocks: responsesItemBlocks(s.terminal.Output, s.model)}
		fillResponsesUsage(s.terminal, func(total, in, out, cached, reasoning int) {
			evt.TokensUsed, evt.InputTokens, evt.OutputTokens, evt.CachedInputTokens = total, in, out, cached
			evt.ReasoningTokens = reasoning
		})
		return evt
	}
	if transportErr != nil {
		if se, ok := errors.AsType[*ssestream.StreamError](transportErr); ok {
			return StreamEvent{Type: "error", Err: responsesStreamFailure(s.name, "", se.Message)}
		}
		return StreamEvent{Type: "error", Err: classify(transportErr)}
	}
	return StreamEvent{Type: "error", Err: NewLLMError(s.name, 0,
		fmt.Errorf("response stream ended without a terminal event: %w", ErrStreamIncomplete))}
}
