package kernel

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rnixai/rnix/skills"
)

func stemSkill(name, description string) skills.SkillInfo {
	return skills.SkillInfo{Manifest: skills.SkillManifest{Name: name, Description: description}}
}

// manyStemSkills mimics a machine with a large shared skill directory: every
// description contains ordinary English words.
func manyStemSkills() []skills.SkillInfo {
	list := []skills.SkillInfo{
		stemSkill("code-review", "Review code changes for bugs. Use when the user asks for a review."),
		stemSkill("release-notes", "Write the release notes for a new version in the changelog."),
		stemSkill("web-report", "把网页内容整理成报告"),
	}
	for i := range 40 {
		list = append(list, stemSkill(fmt.Sprintf("topic%02d-helper", i),
			fmt.Sprintf("Helps with topic%02d. Use this in the project when you need to work on the files.", i)))
	}
	return list
}

func TestStemMatcher_OrdinaryWordsDoNotMatch(t *testing.T) {
	all := manyStemSkills()
	m := NewStemMatcherFromFunc(func() ([]skills.SkillInfo, error) { return all, nil })
	for _, intent := range []string{
		"List the files in the current directory",
		"Fix the failing test in the parser",
		"say hi to me when you are done with this",
	} {
		got, err := m.Match(intent)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("Match(%q) = %d skills %v, want none", intent, len(got), got)
		}
	}

	// Positive controls: relevant intents still match, and only what they mean.
	for intent, want := range map[string]string{
		"Please review the code changes on this branch":                                "code-review",
		"I have a long text here about many things and then want the code-review done": "code-review",
		"整理网页内容":        "web-report",
		"帮我整理一下这个网页的内容": "web-report",
	} {
		got, err := m.Match(intent)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, []string{want}) {
			t.Errorf("Match(%q) = %v, want [%s]", intent, got, want)
		}
	}
}

// spawnStemWithSkills runs a stem agent on the intent "code review" with n
// matching skills whose bodies have the given size.
func spawnStemWithSkills(t *testing.T, n, bodySize int, tools string, remembered []string) *Process {
	t.Helper()
	llmFile := &mockLLMFile{}
	k, _, _ := newTestKernel(t, llmFile)
	llmFile.readData = makeCompleteResponse("done", 10)

	var list []skills.SkillInfo
	for i := range n {
		list = append(list, stemSkill(fmt.Sprintf("s%02d", i), "code review"))
	}
	for i := range 4 * n { // so that the terms above are not common to all skills
		list = append(list, stemSkill(fmt.Sprintf("filler%02d", i), "something else"))
	}
	k.SetStemMatcher(NewStemMatcherFromFunc(func() ([]skills.SkillInfo, error) { return list, nil }))
	k.SetSkillLoader(func(name string) (*skills.SkillInfo, error) {
		return &skills.SkillInfo{
			Manifest: skills.SkillManifest{Name: name, AllowedToolsRaw: tools},
			Body:     strings.Repeat("x", bodySize),
		}, nil
	})
	if remembered != nil {
		dm := NewDiffMemory(8)
		dm.Record("code review", remembered, len(list))
		k.SetDiffMemory(dm)
	}

	pid, err := k.Spawn("code review", stemAgentInfo(), SpawnOpts{TimeoutMs: 5000})
	if err != nil {
		t.Fatal(err)
	}
	proc, ok := k.GetProcess(pid)
	if !ok {
		t.Fatal("process not found")
	}
	select {
	case <-proc.Done:
	case <-time.After(10 * time.Second):
		t.Fatal("process did not finish")
	}
	return proc
}

func TestSpawn_StemSkillLimits(t *testing.T) {
	names := func(n int) []string {
		var out []string
		for i := range n {
			out = append(out, fmt.Sprintf("s%02d", i))
		}
		return out
	}
	tests := []struct {
		name       string
		bodySize   int
		remembered []string
		want       int
	}{
		{"fresh match is capped", 100, nil, maxStemSkills},
		{"total size is capped", maxStemSkillBytes/2 - 10, nil, 2},
		{"a skill larger than the budget is skipped", maxStemSkillBytes + 1, nil, 0},
		{"a short remembered list is reused", 100, names(5), 5},
		{"an oversized remembered list is matched again", 100, names(20), maxStemSkills},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc := spawnStemWithSkills(t, 20, tt.bodySize, "", tt.remembered)
			if len(proc.StemSelected) != tt.want {
				t.Errorf("loaded %d skills %v, want %d", len(proc.StemSelected), proc.StemSelected, tt.want)
			}
		})
	}
}

func TestSpawn_AutoSelectedSkillDoesNotRestrictTools(t *testing.T) {
	proc := spawnStemWithSkills(t, 1, 100, "/dev/shell", nil)
	if len(proc.StemSelected) != 1 {
		t.Fatalf("skill not loaded: %v", proc.StemSelected)
	}
	if len(proc.AllowedDevices) != 0 || len(proc.AllowedTools) != 0 {
		t.Errorf("devices=%v tools=%v, want no restriction", proc.AllowedDevices, proc.AllowedTools)
	}
}
