package main

import (
	"strings"
	"testing"
)

// Story 79.6: the Meta lens shows a Reasoning row after Output only when the
// provider reported a count; the Total is unchanged.
func TestATDD_79_6_MetaLensReasoningRow(t *testing.T) {
	m := newTestInspectorModelWithDetail()
	d := newMetaLensDetailFixtureWithCreation(2, "openai", 1000, 0, 377, 0)
	m.inspector.Detail = d
	if s := stripANSIApprox(m.buildMetaLens(d)); strings.Contains(s, "Reasoning:") {
		t.Errorf("no reasoning count → no row:\n%s", s)
	}
	d.ReasoningTokens = 321
	s := stripANSIApprox(m.buildMetaLens(d))
	oi, ri, ti := strings.Index(s, "Output:"), strings.Index(s, "Reasoning:"), strings.Index(s, "Total:")
	if ri < 0 || oi >= ri || ri >= ti || !strings.Contains(s[ri:ti], "321") {
		t.Fatalf("Reasoning row missing or misplaced (want Output < Reasoning < Total):\n%s", s)
	}
	if !strings.Contains(s[ti:], "1,377") && !strings.Contains(s[ti:], "1377") {
		t.Errorf("Total must stay input+output (1377), reasoning not added:\n%s", s[ti:])
	}
}
