package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/rnixai/rnix/vfs"
)

func runShell(t *testing.T, workDir, command string) string {
	t.Helper()
	f, err := FileFactory(NewDriver(), "/dev/shell")("", vfs.O_RDWR, workDir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Write(context.Background(), []byte(command)); err != nil {
		t.Fatal(err)
	}
	out, err := f.Read(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestShell_LargeOutput(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".rnix"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := runShell(t, dir, "seq 1 1000000; exit 3")

	const total = 6888896 + len("\nexit_code: 3")
	if len(out) > 2*maxOutputChars {
		t.Errorf("result has %d bytes", len(out))
	}
	for _, want := range []string{"1\n2\n3\n", "999999\n1000000\n", fmt.Sprintf("%d bytes in total", total), "exit_code: 3"} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q", want)
		}
	}
	m := regexp.MustCompile(`\[Full output saved to (.*)\]`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no file named in %q", out[len(out)-300:])
	}
	data, err := os.ReadFile(m[1])
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != total || !strings.HasPrefix(string(data), "1\n2\n") || !strings.Contains(string(data), "\n1000000\n") {
		t.Errorf("saved file has %d bytes, want %d", len(data), total)
	}
}

func TestOutputBuffer_BoundedMemory(t *testing.T) {
	t.Setenv("RNIX_DATA_DIR", t.TempDir())
	b := outputBuffer{workDir: t.TempDir()}
	chunk := []byte(strings.Repeat("x", 1<<20))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 150 {
		if n, err := b.Write(chunk); n != len(chunk) || err != nil {
			t.Fatal(n, err)
		}
	}
	_, _ = b.Write([]byte("the end"))
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 16<<20 {
		t.Errorf("allocated %d bytes for 150 MiB of output", used)
	}
	if !strings.HasSuffix(string(b.tail), "xthe end") || len(b.head)+len(b.tail) > 2*maxHeldOutput {
		t.Errorf("head %d, tail %d bytes", len(b.head), len(b.tail))
	}
	path := b.finish()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != maxSavedOutput || b.saved != maxSavedOutput {
		t.Errorf("file has %d bytes, saved = %d", info.Size(), b.saved)
	}
}
