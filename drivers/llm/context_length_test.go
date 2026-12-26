package llm

import (
	"errors"
	"testing"

	"google.golang.org/genai"
)

func TestContextLengthClassification(t *testing.T) {
	tooLong := []string{
		"prompt is too long: 208310 tokens > 200000 maximum",
		"input length and `max_tokens` exceed context limit: 188240 + 21333 > 200000, decrease input length or `max_tokens` and try again",
		"This model's maximum context length is 65536 tokens.",
		"The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).",
		"<400> InternalError.Algo.InvalidParameter: Range of input length should be [1, 129024]",
		"Invalid request: Your request exceeded model token limit: 262144",
		"the request exceeds the available context size",
	}
	other := []string{
		"max_tokens: 64001 > 64000, which is the maximum allowed number of output tokens for this model",
		"`max_tokens` must be greater than `thinking.budget_tokens`",
		"Unable to submit request because it has a maxOutputTokens value of 99999",
		"invalid token in the JSON body",
		"messages: text content blocks must be non-empty",
	}
	classifiers := map[string]func(msg string) error{
		"anthropic": func(msg string) error {
			return (&AnthropicDriver{name: "t"}).classifyError(makeAnthropicAPIErrorWithMsg(400, msg))
		},
		"gemini": func(msg string) error {
			return (&GeminiDriver{name: "t"}).classifyError(genai.APIError{Code: 400, Message: msg})
		},
		"responses": func(msg string) error { return responsesStreamFailure("t", "", msg) },
	}
	for name, classify := range classifiers {
		for _, msg := range tooLong {
			if err := classify(msg); !errors.Is(err, ErrContextLength) {
				t.Errorf("%s: %q is not recognized as too long: %v", name, msg, err)
			}
		}
		for _, msg := range other {
			if err := classify(msg); errors.Is(err, ErrContextLength) {
				t.Errorf("%s: %q was taken for a too long prompt", name, msg)
			}
		}
	}
}
