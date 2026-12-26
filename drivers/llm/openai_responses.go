package llm

// Story 79.5a: OpenAI Responses API driver (driver: openai-responses).
//
// Transport only: request shaping, response normalization and in-stream
// error mapping live in responses_conv.go (shared with the planned Epic 78
// subscription driver). Implements ToolCallingDriver since Story 79.5b.

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/openai/openai-go/v3"
)

// OpenAIResponsesDriver calls POST /responses with an API key.
type OpenAIResponsesDriver struct {
	client           openai.Client
	name             string
	defaultModel     string
	defaultTimeout   time.Duration
	defaultMaxTokens int
	reasoningEffort  string
	reasoningSummary string
	missingKey       missingKeyEnv
}

// WithOpenAIReasoningSummary sets reasoning.summary for the Responses driver.
// "" = auto (default); ResponsesSummaryOff = send no summary field; any other
// value is passed through verbatim.
func WithOpenAIReasoningSummary(summary string) OpenAIOption {
	return func(c *openaiDriverConfig) { c.reasoningSummary = summary }
}

// NewOpenAIResponsesDriver builds the driver. It accepts the same options as
// NewOpenAIDriver (model / key / base URL / timeout / effort / max tokens /
// HTTP client / SDK options); Chat-Completions-only options are ignored.
func NewOpenAIResponsesDriver(name string, opts ...OpenAIOption) *OpenAIResponsesDriver {
	cfg := openaiDriverConfig{timeout: DefaultTimeout}
	for _, o := range opts {
		o(&cfg)
	}
	return &OpenAIResponsesDriver{
		client:           newOpenAISDKClient(cfg.sdkOpts, cfg.baseURL),
		name:             name,
		defaultModel:     cfg.model,
		defaultTimeout:   cfg.timeout,
		defaultMaxTokens: cfg.maxTokens,
		reasoningEffort:  cfg.reasoningEffort,
		reasoningSummary: cfg.reasoningSummary,
		missingKey:       cfg.missingKey,
	}
}

func (d *OpenAIResponsesDriver) Info() DriverInfo {
	return DriverInfo{
		Name:            d.name,
		Provider:        d.name,
		DefaultModel:    d.defaultModel,
		DriverType:      DriverOpenAIResponses,
		ReasoningEffort: d.reasoningEffort,
	}
}

// HealthCheck performs the same lightweight GET /models check as the openai
// driver (same Platform endpoint and key).
func (d *OpenAIResponsesDriver) HealthCheck(ctx context.Context) error {
	if err := d.missingKey.err(d.name); err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	if _, err := d.client.Models.List(ctx); err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	return nil
}

func (d *OpenAIResponsesDriver) options(req LLMRequest) responsesOptions {
	o := responsesOptions{
		Model:           req.Model,
		MaxOutputTokens: d.defaultMaxTokens,
		Effort:          d.reasoningEffort,
		Summary:         d.reasoningSummary,
	}
	if o.Model == "" {
		o.Model = d.defaultModel
	}
	if req.MaxTokens > 0 {
		o.MaxOutputTokens = req.MaxTokens
	}
	if req.ReasoningEffort != "" {
		o.Effort = req.ReasoningEffort
	}
	return o
}

func (d *OpenAIResponsesDriver) timeout(req LLMRequest) time.Duration {
	if t := time.Duration(req.TimeoutMs) * time.Millisecond; t > 0 {
		return t
	}
	return d.defaultTimeout
}

var _ ToolCallingDriver = (*OpenAIResponsesDriver)(nil)

func (d *OpenAIResponsesDriver) Call(ctx context.Context, req LLMRequest) (*LLMResponse, error) {
	return d.callInternal(ctx, req, nil)
}

func (d *OpenAIResponsesDriver) CallWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	return d.callInternal(ctx, req, tools)
}

func (d *OpenAIResponsesDriver) Stream(ctx context.Context, req LLMRequest) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, nil)
}

func (d *OpenAIResponsesDriver) StreamWithTools(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	return d.streamInternal(ctx, req, tools)
}

func (d *OpenAIResponsesDriver) callInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (*LLMResponse, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout(req))
	defer cancel()

	o := d.options(req)
	resp, err := d.client.Responses.New(ctx, buildResponsesParams(req, o, tools))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, NewLLMError(d.name, 0, ErrTimeout)
		}
		return nil, classifyOpenAISDKError(d.name, err)
	}
	// A non-streamed failed response carries its error in the body.
	if resp.Status == "failed" {
		return nil, responsesStreamFailure(d.name, string(resp.Error.Code), resp.Error.Message)
	}
	return convertResponsesResponse(resp, o.Model), nil
}

func (d *OpenAIResponsesDriver) streamInternal(ctx context.Context, req LLMRequest, tools []ToolDef) (<-chan StreamEvent, error) {
	if err := d.missingKey.err(d.name); err != nil {
		return nil, err
	}
	// Timeout applies as an idle timeout on the SSE stream (see streamtimeout.go).
	parent := ctx
	ctx, idle, cancel := NewIdleTimer(parent, d.timeout(req))
	o := d.options(req)
	stream := d.client.Responses.NewStreaming(ctx, buildResponsesParams(req, o, tools)).WithEventsMode()

	ch := make(chan StreamEvent, streamChanBuffer)
	go func() {
		defer close(ch)
		defer cancel()
		defer stream.Close()

		st := &responsesStream{name: d.name, model: o.Model}
		// Stop at the terminal event: a server that keeps the connection open
		// after it must not stall the step until the idle timeout.
		var inBand error
		for !st.done() && stream.Next() {
			idle.Reset()
			cur := stream.Current()
			if inBand = openaiInBandError(cur.RawJSON()); inBand != nil {
				break
			}
			for _, ev := range st.feed(cur) {
				select {
				case ch <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
		sendFinal(parent, ch, st.finish(cmp.Or(inBand, stream.Err()), func(err error) error {
			return streamEndError(ctx, d.name, err, func(err error) error {
				return classifyOpenAISDKError(d.name, err)
			})
		}))
	}()
	return ch, nil
}
