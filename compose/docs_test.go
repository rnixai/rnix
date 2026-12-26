package compose

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

var yamlBlock = regexp.MustCompile("(?s)```yaml\n(.*?)```")

// The examples in the documentation have to be valid.
func TestParse_DocumentedExamplesLoad(t *testing.T) {
	const path = "../lib/skills/using-rnix/references/workflows.md"
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, m := range yamlBlock.FindAllStringSubmatch(string(data), -1) {
		if !strings.Contains(m[1], "agents:") {
			continue
		}
		found++
		if _, err := ParseBytes([]byte(m[1])); err != nil {
			t.Errorf("%s: %v\n%s", path, err, m[1])
		}
	}
	if found == 0 {
		t.Error("no example found")
	}
}
