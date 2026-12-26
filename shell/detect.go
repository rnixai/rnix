package shell

import (
	"regexp"
	"strings"
)

var (
	statementRE  = regexp.MustCompile(`(?i)^(export\s+\w+\s*=|(\w+\s*=\s*)?spawn\s*["'$]|(if|while)\s+\$|for\s+\w+\s+in\s*[\["'$]|fn\s+\w+\s*\(|parallel$|source\s+["'./~$]|[A-Za-z_]\w*\s*=\s*[\[{]|sleep\s+\d\S*$|exit\s+\d+$|wait\s+[\d$]\S*$)`)
	assignmentRE = regexp.MustCompile(`^[A-Za-z_][\w.]*(\[[^\]]*\])?\s*=[^=]`)
)

// LooksLikeScript reports whether multi-line text is an AgentShell script, as
// opposed to a task in plain language. A script with a mistake in it still counts,
// so that the mistake is reported instead of the text being sent to an agent.
func LooksLikeScript(text string) bool {
	if script, err := ParseScript(text); err == nil {
		for _, stmt := range script.Statements {
			// "source code cleanup" parses, too.
			if stmt.Kind != StmtSource || LooksLikeStatement(stmt.Raw) || !strings.ContainsAny(stmt.Source.Path, " \t") {
				return true
			}
		}
		return false // nothing but comments, or headings
	}

	assignmentFirst, first := false, true
	for line := range strings.SplitSeq(stripShebang(text), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if LooksLikeStatement(line) {
			return true
		}
		// After a plain assignment the next lines decide; other text up front
		// means that a script further down is only quoted.
		if first {
			assignmentFirst = assignmentRE.MatchString(line)
		}
		if !assignmentFirst {
			return false
		}
		first = false
	}
	return false
}

// LooksLikeStatement reports whether a line starts like an AgentShell statement.
func LooksLikeStatement(line string) bool {
	return statementRE.MatchString(strings.TrimSpace(line))
}
