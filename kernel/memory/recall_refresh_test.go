package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSteps(t *testing.T, stepsDir, uuid string, modTime time.Time, summaries ...string) string {
	t.Helper()
	dir := filepath.Join(stepsDir, uuid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i, s := range summaries {
		fmt.Fprintf(&b, "{\"step\":%d,\"action\":\"text\",\"summary\":%q}\n", i+1, s)
	}
	path := filepath.Join(dir, "steps.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRecall_ResumedProcessIsIndexedAgain(t *testing.T) {
	root := t.TempDir()
	ri := NewRecallIndex()
	dir := writeSteps(t, root, "u1", time.Now().Add(-time.Hour), "configure kubernetes")
	if err := ri.IndexProcess("u1", dir); err != nil {
		t.Fatal(err)
	}
	writeSteps(t, root, "u1", time.Now(), "configure kubernetes", "migrate postgres")
	if err := ri.IndexProcess("u1", dir); err != nil {
		t.Fatal(err)
	}
	if got := ri.Search("postgres", 5); len(got) != 1 {
		t.Errorf("the step added by the resumed run was not found: %+v", got)
	}
	if got := ri.Search("kubernetes", 5); len(got) != 1 || ri.ProcessCount() != 1 {
		t.Errorf("results = %+v with %d processes, want one of each", got, ri.ProcessCount())
	}
}

func TestRecall_SummaryIsOfTheMatchingStep(t *testing.T) {
	root := t.TempDir()
	ri := NewRecallIndex()
	dir := writeSteps(t, root, "u1", time.Now(), "say hello", "migrate the postgres schema", "say goodbye")
	if err := ri.IndexProcess("u1", dir); err != nil {
		t.Fatal(err)
	}
	got := ri.Search("postgres schema", 5)
	if len(got) != 1 || got[0].Summary != "migrate the postgres schema" {
		t.Errorf("results = %+v, want the summary of step 2", got)
	}
}

func TestRecall_DefaultMaxResults(t *testing.T) {
	root := t.TempDir()
	ri := NewRecallIndex()
	for i := range 6 {
		uuid := fmt.Sprintf("u%d", i)
		if err := ri.IndexProcess(uuid, writeSteps(t, root, uuid, time.Now(), "deploy service")); err != nil {
			t.Fatal(err)
		}
	}
	ri.SetDefaultMaxResults(2)
	if got := ri.Search("deploy", 0); len(got) != 2 {
		t.Errorf("%d results, want the configured 2", len(got))
	}
	if got := ri.Search("deploy", 4); len(got) != 4 {
		t.Errorf("%d results, want the requested 4", len(got))
	}
}

func TestBuildMemoryBlock_ProjectFirst(t *testing.T) {
	cfg, err := ParseMemorySection(map[string]any{"inject": map[string]any{"order": "project_first"}})
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore(t.TempDir(), t.TempDir(), cfg)
	_ = store.Load()
	_ = store.Add("global_memory", "global fact", "")
	_ = store.Add("memory", "project fact", "")
	block := BuildMemoryBlock(store, "")
	if p, g := strings.Index(block, "project fact"), strings.Index(block, "global fact"); p < 0 || g < 0 || p > g {
		t.Errorf("project memory must come first:\n%s", block)
	}
	if _, err := ParseMemorySection(map[string]any{"inject": map[string]any{"order": "sideways"}}); err == nil {
		t.Error("an unknown order was accepted")
	}
}
