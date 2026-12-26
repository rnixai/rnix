package kernel

import (
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/config"
	"github.com/rnixai/rnix/skills"
)

// Skills that exist only in the project reach the prompt and survive a
// compaction like global ones, and the files are not read for every prompt.
func TestProjectSkills_InPromptAndCompaction(t *testing.T) {
	k := newSimpleTestKernel(t, &mockLLMFile{})
	k.SetSkillLoader(func(string) (*skills.SkillInfo, error) { return nil, skillMissing{} })
	reads := 0
	proc := NewProcess(0, "x", nil)
	proc.ProjectConfig = &config.ProjectConfig{SkillLoader: func(name string) (any, error) {
		reads++
		return &skills.SkillInfo{Body: "body of " + name, Manifest: skills.SkillManifest{
			Name: name, Synergies: []skills.SynergyDecl{{With: "beta", Instruction: "use both together"}},
		}}, nil
	}}
	proc.Skills = []string{"alpha", "beta"}

	reg := registerSections(proc, k, "")
	for range 3 {
		if got := reg.Build(); !strings.Contains(got, "use both together") {
			t.Fatalf("no synergy instruction in the prompt:\n%s", got)
		}
	}
	if reads != 2 {
		t.Errorf("%d skill files read for 3 prompts, want 2", reads)
	}
	proc.Skills = []string{"alpha"}
	if got := reg.Build(); strings.Contains(got, "use both together") {
		t.Error("the synergy stayed after a skill was removed")
	}
	if got := k.BuildActiveSkills(proc); len(got) != 1 || got[0].Content != "body of alpha" {
		t.Errorf("active skills = %+v, want alpha", got)
	}
}

type skillMissing struct{}

func (skillMissing) Error() string { return "no such skill" }
