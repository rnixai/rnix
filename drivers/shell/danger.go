package shell

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// checkDangerousCommand refuses commands that would wreck the machine by
// accident: deleting / or the home directory, formatting or overwriting a disk,
// powering off, or feeding a download to an interpreter. It looks at the
// commands a shell would run, not at words inside arguments, quotes, comments or
// here-documents.
//
// It is NOT a security boundary. Variables, scripts and other programs get
// around it easily; restricting an agent means not giving it Bash.
func checkDangerousCommand(cmd string) error {
	return checkScript(cmd, 0)
}

const maxNestedScripts = 8

var (
	forkBomb        = regexp.MustCompile(`:\(\)\s*\{\s*:\|\s*:\s*&\s*\}\s*;`)
	assignment      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	diskDevice      = regexp.MustCompile(`^/dev/(sd|hd|vd|xvd|nvme|mmcblk)`)
	authFile        = regexp.MustCompile(`^/etc/(passwd|shadow|sudoers)\b`)
	interpreterName = regexp.MustCompile(`^(python|perl|ruby)[0-9.]*$`)

	shellNames    = []string{"sh", "bash", "dash", "zsh", "ksh"}
	shellKeywords = []string{"if", "then", "elif", "else", "while", "until", "do", "!", "{", "}"}

	// Commands that run another command, with those of their options that take a
	// separate value.
	wrappers = map[string][]string{
		"sudo": {"-u", "-g", "-p", "-C", "-h", "-U", "-r", "-t"}, "doas": {"-u", "-C"},
		"env": {"-u", "-C"}, "nice": {"-n"}, "ionice": {"-c", "-n", "-p"},
		"timeout": {"-k", "-s"}, "stdbuf": {"-i", "-o", "-e"}, "exec": {"-a"},
		"xargs": {"-I", "-n", "-P", "-d", "-L", "-s", "-E", "-a"},
		"nohup": nil, "command": nil, "time": nil, "setsid": nil, "busybox": nil, "builtin": nil,
	}
)

func checkScript(script string, depth int) error {
	if depth > maxNestedScripts {
		return nil
	}
	if forkBomb.MatchString(script) {
		return blocked("fork bomb")
	}
	commands, nested := splitCommands(script)
	for _, c := range commands {
		if err := c.check(depth); err != nil {
			return err
		}
	}
	for _, n := range nested {
		if err := checkScript(n, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func blocked(what string) error {
	return fmt.Errorf("dangerous command blocked: %s", what)
}

// simpleCommand is one command of a script, with quotes removed.
type simpleCommand struct {
	words    []string
	writes   []string // targets of output redirections
	download bool     // reads the output of curl or wget
}

func (c simpleCommand) check(depth int) error {
	for _, target := range c.writes {
		if diskDevice.MatchString(target) {
			return blocked("writes to the disk " + target)
		}
		if authFile.MatchString(target) {
			return blocked("overwrites " + target)
		}
	}
	words := commandWords(c.words)
	if len(words) == 0 {
		return nil
	}
	name, args := path.Base(words[0]), words[1:]
	switch {
	case name == "rm":
		return checkRm(args)
	case name == "mkfs" || strings.HasPrefix(name, "mkfs."):
		return blocked(name + " formats a file system")
	case name == "halt" || name == "poweroff" || name == "shutdown" || name == "reboot":
		return blocked(name + " stops the machine")
	case name == "systemctl":
		if slices.ContainsFunc(args, func(a string) bool { return a == "halt" || a == "poweroff" || a == "reboot" }) {
			return blocked("systemctl stops the machine")
		}
	case name == "dd":
		for _, a := range args {
			if target, ok := strings.CutPrefix(a, "of="); ok && strings.HasPrefix(target, "/dev/") && target != "/dev/null" && target != "/dev/stdout" {
				return blocked("dd writes to " + target)
			}
		}
	case name == "chmod":
		if slices.Contains(args, "777") || slices.Contains(args, "0777") {
			for _, a := range args {
				if isRoot(a) || a == "/etc" || strings.HasPrefix(a, "/etc/") {
					return blocked("chmod 777 on " + a)
				}
			}
		}
	case name == "rnix":
		// rnix -i is governed by MaxSpawnDepth via RNIX_PARENT_PID.
		if len(args) > 0 && args[0] == "apply" {
			return blocked("rnix apply cannot be nested")
		}
	case name == "eval":
		return checkScript(strings.Join(args, " "), depth+1)
	case slices.Contains(shellNames, name):
		script, inline, stdin := shellInput(args)
		if inline {
			return checkScript(script, depth+1)
		}
		if stdin && c.download {
			return blocked("runs a download in " + name)
		}
	case interpreterName.MatchString(name):
		if c.download && interpreterReadsStdin(args) {
			return blocked("runs a download in " + name)
		}
	}
	return nil
}

// commandWords drops everything in front of the command that is really run:
// keywords, assignments, and wrappers such as sudo with their options.
func commandWords(words []string) []string {
	for len(words) > 0 {
		if slices.Contains(shellKeywords, words[0]) || assignment.MatchString(words[0]) {
			words = words[1:]
			continue
		}
		name := path.Base(words[0])
		withValue, ok := wrappers[name]
		if !ok {
			return words
		}
		words = words[1:]
		for len(words) > 0 && len(words[0]) > 1 && words[0][0] == '-' {
			if name == "command" && strings.ContainsAny(words[0], "vV") {
				return nil // only looks the command up
			}
			skip := 1
			if slices.Contains(withValue, words[0]) {
				skip = 2
			}
			words = words[min(skip, len(words)):]
		}
		if name == "timeout" && len(words) > 0 {
			words = words[1:] // the duration
		}
	}
	return nil
}

func checkRm(args []string) error {
	recursive := false
	for _, a := range args {
		if a == "--no-preserve-root" {
			return blocked("rm --no-preserve-root")
		}
		if a == "--recursive" || len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsAny(a, "rR") {
			recursive = true
		}
	}
	for _, a := range args {
		if isRoot(a) {
			return blocked("rm on " + a)
		}
		home := strings.TrimRight(strings.TrimSuffix(a, "/*"), "/")
		if recursive && (home == "~" || home == "$HOME" || home == "${HOME}") {
			return blocked("rm on the home directory")
		}
	}
	return nil
}

// isRoot reports whether p names / or everything directly in it.
func isRoot(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(strings.TrimSuffix(p, "*")) == "/"
}

// shellInput tells what a shell started with args runs: an inline script (-c),
// its standard input, or neither (a script file).
func shellInput(args []string) (script string, inline, stdin bool) {
	for i, a := range args {
		if a == "-" || a == "-s" {
			return "", false, true
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		if !strings.HasPrefix(a, "-") {
			return "", false, false
		}
		if strings.Contains(a, "c") {
			for _, s := range args[i+1:] {
				if !strings.HasPrefix(s, "-") {
					return s, true, false
				}
			}
			return "", false, false
		}
	}
	return "", false, true
}

// interpreterReadsStdin reports whether python, perl or ruby takes its program
// from standard input, rather than from a file, -m, -c or -e.
func interpreterReadsStdin(args []string) bool {
	for _, a := range args {
		if a == "-" {
			return true
		}
		if !strings.HasPrefix(a, "-") || !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "mceE") {
			return false
		}
	}
	return true
}

type redirect int

const (
	noRedirect redirect = iota
	redirectOut
	redirectIn
	redirectHeredoc
)

// splitCommands splits a script into its simple commands. The contents of
// command and process substitutions are returned separately.
func splitCommands(s string) (commands []simpleCommand, nested []string) {
	var (
		cur      simpleCommand
		word     strings.Builder
		inWord   bool
		pending  redirect
		heredocs []string
		download bool // an earlier command of this pipeline is curl or wget
	)
	endWord := func() {
		if !inWord {
			return
		}
		switch pending {
		case noRedirect:
			cur.words = append(cur.words, word.String())
		case redirectOut:
			cur.writes = append(cur.writes, word.String())
		case redirectHeredoc:
			heredocs = append(heredocs, word.String())
		}
		word.Reset()
		inWord, pending = false, noRedirect
	}
	endCommand := func(piped bool) {
		endWord()
		pending = noRedirect
		if len(cur.words) > 0 || len(cur.writes) > 0 {
			cur.download = download
			commands = append(commands, cur)
			if w := commandWords(cur.words); len(w) > 0 && (path.Base(w[0]) == "curl" || path.Base(w[0]) == "wget") {
				download = true
			}
		}
		cur = simpleCommand{}
		if !piped {
			download = false
		}
	}
	// substitution reads $(...) or `...` at i and returns the index after it.
	substitution := func(i int) int {
		inWord = true
		if s[i] == '`' {
			end := i + 1
			for end < len(s) && s[end] != '`' {
				if s[end] == '\\' {
					end++
				}
				end++
			}
			end = min(end, len(s))
			nested = append(nested, s[i+1:end])
			return end + 1
		}
		end := closingParen(s, i+2)
		nested = append(nested, s[i+2:end])
		return end + 1
	}

	for i := 0; i < len(s); {
		c := s[i]
		next := byte(0)
		if i+1 < len(s) {
			next = s[i+1]
		}
		switch {
		case c == '\\':
			if next != 0 && next != '\n' {
				word.WriteByte(next)
				inWord = true
			}
			i += 2
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				end = len(s) - i - 1
			}
			word.WriteString(s[i+1 : i+1+end])
			inWord = true
			i += end + 2
		case c == '"':
			inWord = true
			for i++; i < len(s) && s[i] != '"'; {
				switch {
				case s[i] == '\\' && i+1 < len(s):
					word.WriteByte(s[i+1])
					i += 2
				case s[i] == '`' || s[i] == '$' && i+1 < len(s) && s[i+1] == '(':
					i = substitution(i)
				default:
					word.WriteByte(s[i])
					i++
				}
			}
			i++
		case c == '`' || c == '$' && next == '(':
			i = substitution(i)
		case (c == '<' || c == '>') && next == '(':
			endWord()
			i = substitution(i)
		case c == '#' && !inWord:
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '\n':
			endCommand(false)
			i++
			for _, delim := range heredocs {
				i = skipHeredoc(s, i, delim)
			}
			heredocs = nil
		case c == ' ' || c == '\t' || c == '\r':
			endWord()
			i++
		case c == '>' || c == '&' && next == '>':
			if c == '&' {
				i++
			}
			if strings.Trim(word.String(), "0123456789") == "" { // the descriptor in 2>
				word.Reset()
				inWord = false
			}
			endWord()
			for i++; i < len(s) && (s[i] == '>' || s[i] == '|' || s[i] == '&'); {
				i++
			}
			pending = redirectOut
		case c == '<':
			endWord()
			switch {
			case strings.HasPrefix(s[i:], "<<<"):
				pending = redirectIn
				i += 3
			case next == '<':
				pending = redirectHeredoc
				i += 2
				if i < len(s) && s[i] == '-' {
					i++
				}
			default:
				pending = redirectIn
				i++
				if i < len(s) && s[i] == '&' {
					i++
				}
			}
		case c == '|':
			endCommand(next != '|')
			i++
			if next == '|' || next == '&' {
				i++
			}
		case c == ';' || c == '&' || c == '(' || c == ')':
			endCommand(false)
			i++
		default:
			word.WriteByte(c)
			inWord = true
			i++
		}
	}
	endCommand(false)
	return commands, nested
}

// closingParen returns the index of the parenthesis that closes the one before
// i, or len(s).
func closingParen(s string, i int) int {
	for depth := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return len(s)
			}
			i += end + 1
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(s)
}

// skipHeredoc returns the index after the here-document that starts at i.
func skipHeredoc(s string, i int, delim string) int {
	for i < len(s) {
		line, _, _ := strings.Cut(s[i:], "\n")
		i = min(i+len(line)+1, len(s))
		if strings.TrimLeft(line, "\t") == delim {
			break
		}
	}
	return i
}
