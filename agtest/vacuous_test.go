package agtest

import (
	"context"
	"testing"
)

// A test must not pass without checking anything.
func TestParse_RejectsWhatWouldNotBeChecked(t *testing.T) {
	const head = "version: \"1.0\"\nname: x\nintent: do\nagent: {name: a}\n"
	if _, err := ParseBytes([]byte(head + "assert: {output: {contains: [a]}}\n")); err != nil {
		t.Fatalf("a correct test: %v", err)
	}
	for name, body := range map[string]string{
		"misspelled assertion": "assert: {output: {contain: [a]}}\n",
		"misspelled assert":    "asserts: {output: {contains: [a]}}\n",
		"empty assert":         "assert: {}\n",
	} {
		if _, err := ParseBytes([]byte(head + body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRunner_NegativeAssertionsNeedSuccess(t *testing.T) {
	negative := &AssertConfig{Output: &OutputAssert{NotContains: []string{"x"}}, Syscalls: &SyscallAssert{Excludes: []string{"Kill"}}}
	positive := &AssertConfig{Output: &OutputAssert{Contains: []string{"refused"}}}
	for name, tc := range map[string]struct {
		assert *AssertConfig
		want   CaseStatus
	}{"only negative": {negative, StatusError}, "expects the output": {positive, StatusPassed}} {
		r := &Runner{Executor: &MockExecutor{Cases: map[string]mockExecutorCase{
			"do": {result: &ExecutionResult{Output: "refused", ExitCode: 1}},
		}}}
		cr := r.runCase(context.Background(), &TestCaseSpec{Name: "t", Intent: "do", Agent: AgentConfig{Name: "a"}, Assert: tc.assert})
		if cr.Status != tc.want {
			t.Errorf("%s: %s, want %s", name, cr.Status, tc.want)
		}
	}
}

func TestParse_ShippedSpecs(t *testing.T) {
	for _, dir := range []string{"../tests/agtest/tier1", "../tests/agtest/tier2"} {
		if _, err := ParseDir(dir); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
	}
}
