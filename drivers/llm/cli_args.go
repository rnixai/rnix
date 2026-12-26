package llm

import (
	"fmt"
	"os"
	"os/exec"
)

// maxCLIArgBytes is the longest text passed as one command-line argument.
// Linux refuses to start a program with an argument of 128 KiB or more
// (MAX_ARG_STRLEN, which includes the closing NUL).
const maxCLIArgBytes = 128<<10 - 1

// passQwenSystemPrompt hands over a system prompt that is too long for
// --system-prompt. Qwen Code reads it from the file named by QWEN_SYSTEM_MD and
// treats it the same way. It returns the function that removes the file.
func passQwenSystemPrompt(cmd *exec.Cmd, systemPrompt string) (cleanup func(), err error) {
	if len(systemPrompt) <= maxCLIArgBytes {
		return func() {}, nil
	}
	f, err := os.CreateTemp("", "rnix-qwen-sys-*.md")
	if err != nil {
		return nil, fmt.Errorf("create system prompt tempfile: %w", err)
	}
	_, err = f.WriteString(systemPrompt)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return nil, fmt.Errorf("write system prompt tempfile: %w", err)
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "QWEN_SYSTEM_MD="+f.Name())
	return func() { _ = os.Remove(f.Name()) }, nil
}
