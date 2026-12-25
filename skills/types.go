package skills

import (
	"encoding/json"
	"strings"
	"unicode"
)

// SynergyDecl declares a synergy with another Skill.
type SynergyDecl struct {
	With        string `yaml:"with"`        // target Skill name
	Instruction string `yaml:"instruction"` // emergent instruction appended to system prompt
}

// SkillManifest represents the parsed YAML frontmatter of a SKILL.md file.
type SkillManifest struct {
	Name            string            `yaml:"name"`
	Description     string            `yaml:"description"`
	AllowedToolsRaw string            `yaml:"allowed-tools"`
	Metadata        map[string]string `yaml:"metadata"`
	Synergies       []SynergyDecl     `yaml:"synergy,omitempty"`
	SearchHint      string            `yaml:"search_hint,omitempty"` // keyword hint for discover_skill scoring
}

// AllowedTools returns the declared semantic tool names (e.g. Read, Bash,
// IntentDecompose). Legacy device-path declarations (/dev/fs, /dev/shell …) are
// still accepted during the Story 54.1 compatibility period; the kernel's
// spawn/specialize normalization maps either form to the process's AllowedTools
// (tool-level enforcement) + AllowedDevices (device-root routing) per Story 54.5.
// The raw value is a space-separated string per Agent Skills standard; commas are
// accepted too. A pattern like Bash(git add:*) stays in one piece.
func (m *SkillManifest) AllowedTools() []string {
	if m.AllowedToolsRaw == "" {
		return nil
	}
	depth := 0
	return strings.FieldsFunc(m.AllowedToolsRaw, func(r rune) bool {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		}
		return depth <= 0 && (r == ',' || unicode.IsSpace(r))
	})
}

// UnmarshalYAML accepts what skills written for other agents contain:
// allowed-tools as a list, and metadata with nested values. rnix does not use
// metadata, so nothing in it may keep a skill from loading.
func (m *SkillManifest) UnmarshalYAML(unmarshal func(any) error) error {
	var raw struct {
		Name         string        `yaml:"name"`
		Description  string        `yaml:"description"`
		AllowedTools stringOrList  `yaml:"allowed-tools"`
		Metadata     looseMetadata `yaml:"metadata"`
		Synergies    []SynergyDecl `yaml:"synergy,omitempty"`
		SearchHint   string        `yaml:"search_hint,omitempty"`
	}
	if err := unmarshal(&raw); err != nil {
		return err
	}
	*m = SkillManifest{
		Name: raw.Name, Description: raw.Description, AllowedToolsRaw: string(raw.AllowedTools),
		Metadata: raw.Metadata, Synergies: raw.Synergies, SearchHint: raw.SearchHint,
	}
	return nil
}

type stringOrList string

func (s *stringOrList) UnmarshalYAML(unmarshal func(any) error) error {
	var list []string
	if err := unmarshal(&list); err == nil {
		*s = stringOrList(strings.Join(list, " "))
		return nil
	}
	return unmarshal((*string)(s))
}

// looseMetadata keeps scalars as text and everything else as JSON.
type looseMetadata map[string]string

func (m *looseMetadata) UnmarshalYAML(unmarshal func(any) error) error {
	var values map[string]metadataValue
	if err := unmarshal(&values); err != nil {
		return nil // not a mapping
	}
	*m = make(looseMetadata, len(values))
	for k, v := range values {
		(*m)[k] = string(v)
	}
	return nil
}

type metadataValue string

func (v *metadataValue) UnmarshalYAML(unmarshal func(any) error) error {
	if err := unmarshal((*string)(v)); err == nil {
		return nil
	}
	var value any
	if err := unmarshal(&value); err != nil {
		return nil
	}
	if data, err := json.Marshal(value); err == nil {
		*v = metadataValue(data)
	}
	return nil
}

// SkillInfo combines a skill's manifest with its body content.
type SkillInfo struct {
	Manifest SkillManifest
	Body     string
	Dir      string // absolute path to the skill directory on disk
}
