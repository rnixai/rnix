package kernel

import (
	"testing"

	"github.com/rnixai/rnix/skills"
)

func TestFinishProcess_CallerJudgesTheRun(t *testing.T) {
	k, _ := newStemReRankKernel(t, func() ([]skills.SkillInfo, error) { return nil, nil })
	for _, judged := range []bool{false, true} {
		name := map[bool]string{false: "by-kernel", true: "by-caller"}[judged]
		pid, err := k.Spawn("x", testNamedAgentForReRank(name, "s"), SpawnOpts{JudgedByCaller: judged})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := k.Wait(pid); err != nil {
			t.Fatal(err)
		}
		history, err := k.reputationStoreForStem.GetHistory(name)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 1, true: 0}[judged]; len(history) != want {
			t.Errorf("%s: %d records, want %d", name, len(history), want)
		}
	}
}
