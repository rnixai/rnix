package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/rnixai/rnix/internal/atomicfile"
	"github.com/rnixai/rnix/kernel/memory"
)

// ToolCheck returns an error if the caller may not grant one of tools (tool names
// or device paths) to a skill. Nil means that the caller has no limits.
type ToolCheck func(tools []string) error

// SkillManager handles runtime skill create/patch/delete operations.
// Operations are scoped to the project-level .rnix/skills/ directory.
type SkillManager struct {
	projectSkillDir string // absolute path to .rnix/skills/
}

// NewSkillManager creates a new SkillManager.
func NewSkillManager(projectSkillDir string) *SkillManager {
	return &SkillManager{projectSkillDir: projectSkillDir}
}

// ProjectManager returns the SkillManager for the project at projectDir. Outside a
// project there is none: creating .rnix would turn the directory into one.
func ProjectManager(projectDir string) (*SkillManager, error) {
	if projectDir == "" {
		return nil, fmt.Errorf("skills can only be managed inside a project")
	}
	root := filepath.Join(projectDir, ".rnix")
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("skills can only be managed inside a project: %s has no .rnix directory (rnix init creates it)", projectDir)
	}
	return NewSkillManager(filepath.Join(root, "skills")), nil
}

// ProjectWriter creates the skills that are suggested after a process has ended,
// in the project of that process. It implements memory.SkillWriter.
type ProjectWriter struct{}

// CreateSkill creates a skill without a limit on its tools: a skill only ever
// narrows what the process that loads it may use.
func (ProjectWriter) CreateSkill(projectDir, name, description, allowedTools, body string) error {
	m, err := ProjectManager(projectDir)
	if err != nil {
		return err
	}
	return m.Create(name, description, allowedTools, body, nil)
}

// Create writes a new SKILL.md file after triple validation.
func (m *SkillManager) Create(name, description, allowedTools, body string, allowed ToolCheck) error {
	if err := validateSkillName(name); err != nil {
		return err
	}

	skillDir := filepath.Join(m.projectSkillDir, name)
	if _, err := os.Stat(skillDir); err == nil {
		return fmt.Errorf("skill %q already exists", name)
	}

	if err := m.tripleValidation(name, description, allowedTools, body, allowed); err != nil {
		return err
	}

	content, err := renderSkillFile(name, description, allowedTools, body)
	if err != nil {
		return err
	}
	return m.writeSkillFile(name, content)
}

// Patch updates the body of an existing SKILL.md, preserving frontmatter.
func (m *SkillManager) Patch(name, newBody string, allowed ToolCheck) error {
	if err := validateSkillName(name); err != nil {
		return err
	}

	skillPath := filepath.Join(m.projectSkillDir, name, "SKILL.md")
	data, err := os.ReadFile(skillPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("skill %q not found", name)
		}
		return fmt.Errorf("read skill %q: %w", name, err)
	}

	frontmatter, _, err := parseSKILLMD(string(data), false)
	if err != nil {
		return fmt.Errorf("parse existing skill: %w", err)
	}

	var manifest SkillManifest
	if err := yaml.Unmarshal([]byte(frontmatter), &manifest); err != nil {
		return fmt.Errorf("parse frontmatter: %w", err)
	}

	if err := m.tripleValidation(manifest.Name, manifest.Description, manifest.AllowedToolsRaw, newBody, allowed); err != nil {
		return err
	}

	// The frontmatter stays as it is, with fields that rnix does not know.
	return m.writeSkillFile(name, "---\n"+frontmatter+"\n---\n\n"+newBody+"\n")
}

// Delete removes a skill directory. Only project-level skills can be deleted.
func (m *SkillManager) Delete(name string) error {
	if err := validateSkillName(name); err != nil {
		return err
	}

	skillDir := filepath.Join(m.projectSkillDir, name)
	if _, err := os.Stat(skillDir); os.IsNotExist(err) {
		return fmt.Errorf("skill %q not found", name)
	}

	return os.RemoveAll(skillDir)
}

// tripleValidation performs security scan + frontmatter validation + permission boundary check.
func (m *SkillManager) tripleValidation(name, description, allowedTools, body string, allowed ToolCheck) error {
	// 1. Security scan (reuse kernel/memory scanner)
	fullContent := body
	if description != "" {
		fullContent = description + "\n" + body
	}
	if result := memory.ScanContent(fullContent); result.Rejected {
		return fmt.Errorf("security scan rejected: %s", result.Reason)
	}

	// 2. Frontmatter validation
	if err := validateFrontmatter(name, description, allowedTools); err != nil {
		return fmt.Errorf("frontmatter validation: %w", err)
	}

	// 3. Permission boundary check
	manifest := SkillManifest{AllowedToolsRaw: allowedTools}
	if tools := manifest.AllowedTools(); allowed != nil && len(tools) > 0 {
		if err := allowed(tools); err != nil {
			return fmt.Errorf("permission boundary: %w", err)
		}
	}

	return nil
}

// validateSkillName rejects names with path traversal characters.
func validateSkillName(name string) error {
	if name == "" {
		return fmt.Errorf("skill name is required")
	}
	if name == "." || strings.Contains(name, "..") {
		return fmt.Errorf("invalid skill name %q: path traversal not allowed", name)
	}
	if strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("invalid skill name %q: path separator not allowed", name)
	}
	return nil
}

// knownToolNames is the canonical semantic tool-name vocabulary accepted by
// validateFrontmatter (Story 54.1, Decision 45 revision ②). allowed-tools may
// now name a tool directly (e.g. `Read`) rather than a device path, so
// enforcement can be tool-level (allowed-tools:Read permits Read but denies
// Write though both live under /dev/fs).
//
// The skills package cannot import kernel (kernel imports skills — cycle), so
// this set is a curated mirror of the tool names registered across the VFS
// device drivers + kernel meta actions. It must track those registries; new
// tools should be added here. Story 54.2 renamed the Rnix-unique tool names
// (intent_*, memory_*, skill_manage) plus the meta tools complete/replan to
// PascalCase (Decision 45 R2′); the entries below are the post-rename forms.
//
// Device paths (/dev/*, /mnt/mcp/*) remain accepted during the compatibility
// period (see validateFrontmatter); this set only governs the tool-name form.
var knownToolNames = map[string]struct{}{
	// /dev/fs
	"Read": {}, "Write": {}, "Edit": {}, "Glob": {}, "Grep": {},
	// /dev/shell
	"Bash": {},
	// /dev/lsp, /dev/web, /dev/tty
	"LSP": {}, "WebFetch": {}, "WebSearch": {}, "AskUserQuestion": {},
	// /dev/tasks
	"TaskCreate": {}, "TaskGet": {}, "TaskList": {}, "TaskUpdate": {},
	// /dev/cron
	"CronCreate": {}, "CronDelete": {}, "CronList": {},
	// /dev/intent
	"IntentDecompose": {}, "IntentConfirm": {}, "IntentExecute": {}, "IntentStatus": {},
	// /dev/memory
	"MemoryCommit": {}, "MemoryRecall": {}, "MemoryProfile": {},
	// /dev/skills
	"SkillManage": {},
	// kernel meta actions
	"Agent": {}, "Skill": {}, "ToolSearch": {}, "EnterPlanMode": {}, "Replan": {}, "Complete": {},
}

// isKnownToolName reports whether v is a recognized semantic tool name.
func isKnownToolName(v string) bool {
	_, ok := knownToolNames[v]
	return ok
}

// IsKnownToolName reports whether v is a recognized semantic tool name. Exported
// for the kernel's spawn/specialize declared-value normalization (Story 54.5):
// it must distinguish a known meta tool (Complete / Agent — no device backing, so
// tools-only) from an unknown value (skipped), without duplicating this curated
// tool-name mirror in the kernel package.
func IsKnownToolName(v string) bool { return isKnownToolName(v) }

// isDevicePath reports whether v is a legacy device-path form of allowed-tools
// (accepted during the Story 54.1 compatibility period).
func isDevicePath(v string) bool {
	return strings.HasPrefix(v, "/dev/") || strings.HasPrefix(v, "/mnt/mcp/")
}

// validateFrontmatter checks name is non-empty, description is non-empty, and
// each allowed_tools entry is either a known semantic tool name (Story 54.1) or
// a legacy device path (compatibility period). Values that are neither are
// rejected.
func validateFrontmatter(name, description, allowedTools string) error {
	if name == "" {
		return fmt.Errorf("skill name is required")
	}
	if description == "" {
		return fmt.Errorf("skill description is required")
	}
	for tool := range strings.FieldsSeq(allowedTools) {
		if !isKnownToolName(tool) && !isDevicePath(tool) {
			return fmt.Errorf("invalid allowed-tools entry %q: must be a known tool name (e.g. Read, Bash) or a device path (/dev/ or /mnt/mcp/)", tool)
		}
	}
	return nil
}

// renderSkillFile generates the complete SKILL.md content.
func renderSkillFile(name, description, allowedTools, body string) (string, error) {
	allowedTools = strings.Join(strings.Fields(allowedTools), " ")
	var sb strings.Builder
	sb.WriteString("---\n")
	fmt.Fprintf(&sb, "name: %s\n", yamlQuoteIfNeeded(name))
	fmt.Fprintf(&sb, "description: %s\n", yamlQuoteIfNeeded(description))
	if allowedTools != "" {
		fmt.Fprintf(&sb, "allowed-tools: %s\n", yamlQuoteIfNeeded(allowedTools))
	}
	sb.WriteString("---\n\n")
	sb.WriteString(body)
	sb.WriteString("\n")

	// A file that does not load again would be a skill that silently is not there.
	content := sb.String()
	var got SkillManifest
	frontmatter, _, err := parseSKILLMD(content, false)
	if err == nil {
		err = yaml.Unmarshal([]byte(frontmatter), &got)
	}
	if err != nil {
		return "", fmt.Errorf("the skill cannot be stored: %w", err)
	}
	if got.Name != name || got.Description != description || got.AllowedToolsRaw != allowedTools {
		return "", fmt.Errorf("the skill cannot be stored: its name, description or allowed tools contain characters that YAML changes")
	}
	return content, nil
}

// plainYAML matches text that needs no quotes in YAML.
var plainYAML = regexp.MustCompile(`^[A-Za-z/][A-Za-z0-9 _./,()+-]*$`)

// yamlQuoteIfNeeded returns s as a YAML scalar that reads back as the string s.
func yamlQuoteIfNeeded(s string) string {
	switch strings.ToLower(s) {
	case "true", "false", "null", "yes", "no", "on", "off", "y", "n":
	default:
		if plainYAML.MatchString(s) && !strings.HasSuffix(s, " ") {
			return s
		}
	}
	var sb strings.Builder
	sb.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			sb.WriteByte('\\')
			sb.WriteRune(r)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// writeSkillFile creates the skill directory and writes the SKILL.md file.
func (m *SkillManager) writeSkillFile(name, content string) error {
	skillDir := filepath.Join(m.projectSkillDir, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return fmt.Errorf("create skill directory: %w", err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := atomicfile.Rewrite(skillPath, []byte(content)); err != nil {
		return fmt.Errorf("write SKILL.md: %w", err)
	}
	return nil
}
