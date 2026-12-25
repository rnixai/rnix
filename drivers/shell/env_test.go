package shell

import (
	"context"
	"strings"
	"testing"

	"github.com/rnixai/rnix/internal/childenv"
	"github.com/rnixai/rnix/vfs"
)

func TestShell_DoesNotSeeConfiguredKeys(t *testing.T) {
	t.Setenv("SHELL_ENV_TEST_KEY", "secret")
	t.Setenv("SHELL_ENV_TEST_OTHER", "kept")
	childenv.Hide("SHELL_ENV_TEST_KEY")
	f, err := FileFactory(NewDriverWithOptions(DriverOpts{}), "/dev/shell")("", vfs.O_RDWR, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Write(context.Background(), []byte("env")); err != nil {
		t.Fatal(err)
	}
	out, _ := f.Read(0)
	if strings.Contains(string(out), "secret") || !strings.Contains(string(out), "SHELL_ENV_TEST_OTHER=kept") {
		t.Errorf("environment of the command:\n%s", out)
	}
}
