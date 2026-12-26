package skillpkg

import (
	"fmt"
	"strings"
	"time"
)

// SkillPackage represents a downloaded skill package from the community registry.
type SkillPackage struct {
	Name     string `yaml:"name"`
	Version  string `yaml:"version"`
	Checksum string `yaml:"checksum"` // "sha256:<hex>"
	Data     []byte `yaml:"-"`        // raw .tar.gz content
}

// SkillVersion represents version metadata for a skill in the registry.
type SkillVersion struct {
	Version  string `yaml:"version"`
	Checksum string `yaml:"checksum"`
	URL      string `yaml:"url"`
}

// RegistryEntry represents a locally installed skill in the registry.
type RegistryEntry struct {
	Name        string    `yaml:"name,omitempty"`
	Version     string    `yaml:"version"`
	InstalledAt time.Time `yaml:"installed_at"`
	Source      string    `yaml:"source"` // "community"
	Checksum    string    `yaml:"checksum"`
}

// SkillIndex represents the index response from the community registry.
type SkillIndex struct {
	Skills []SkillIndexEntry `yaml:"skills"`
}

// SkillIndexEntry represents a single entry in the skill index.
type SkillIndexEntry struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description" json:"description"`
	Latest      string `yaml:"latest" json:"version"`
	Downloads   int    `yaml:"downloads" json:"downloads"`
}

// SearchResult represents a single result from a skill search.
type SearchResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
	Downloads   int    `json:"downloads"`
}

// InstallOpts configures installation behavior.
type InstallOpts struct {
	Force bool // overwrite existing installation
}

// InstallResult captures the outcome of a skill installation.
//
// Story 47.3 AC3: Scope/Namespace/Path record the writeScope where the skill
// landed; CLI uses these to render `(<scope>/<ns>: <path>)` metadata while
// keeping the legacy three-field shape (Name/Version/Fresh) intact for
// downstream JSON consumers.
type InstallResult struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Fresh     bool   `json:"fresh"`               // true if newly installed, false if overwritten
	Scope     string `json:"scope,omitempty"`     // "project" / "user"
	Namespace string `json:"namespace,omitempty"` // "native" / "agents"
	Path      string `json:"path,omitempty"`      // absolute path to the installed skill directory
}

// UpdateResult captures the outcome of a skill update check.
//
// Story 47.3 AC4: Scope/Namespace/Path record where the updated skill lives —
// Update writes back to the origin scope (no silent migration), so these fields
// reflect the origin location not the installer's configured writeScope.
type UpdateResult struct {
	Name       string `json:"name"`
	OldVersion string `json:"old_version"`
	NewVersion string `json:"new_version"`
	Updated    bool   `json:"updated"`
	Scope      string `json:"scope,omitempty"`     // "project" / "user" — origin scope
	Namespace  string `json:"namespace,omitempty"` // "native" / "agents" — origin namespace
	Path       string `json:"path,omitempty"`      // absolute path to the skill directory under origin scope
}

// UpdateFailure is one skill that UpdateAll could not update.
type UpdateFailure struct {
	Name string
	Err  error
}

// UpdateAllError lists the skills UpdateAll could not update. The results
// returned next to it are valid.
type UpdateAllError struct {
	Failures []UpdateFailure
}

func (e *UpdateAllError) Error() string {
	msgs := make([]string, len(e.Failures))
	for i, f := range e.Failures {
		msgs[i] = fmt.Sprintf("%s: %v", f.Name, f.Err)
	}
	return "update failed for " + strings.Join(msgs, "; ")
}

// UpdateOpts configures update behavior.
type UpdateOpts struct {
	Force bool // force update even if versions match
}

// ListEntry represents a skill in the combined list output.
type ListEntry struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Path        string `json:"path"` // absolute path under the winning scope (Story 47.2 AC2)
	Description string `json:"description"`
	Source      string `json:"source"`    // "community" (installed from the registry) or "local"
	Scope       string `json:"scope"`     // "project" / "user" — winning ScopePath.Scope (Story 47.2 AC4)
	Namespace   string `json:"namespace"` // "native" / "agents" — winning ScopePath.Namespace (Story 47.2 AC4)
	Shadowed    bool   `json:"shadowed"`  // reserved for 47.3 --include-shadowed flag; always false in 47.2 result
}

// ShadowWarning describes a same-name skill conflict between two scopes,
// emitted by ListAll for every shadowed (lower-priority) entry. Story 47.2 AC3.
type ShadowWarning struct {
	SkillName     string `json:"skill_name"`
	WinningPath   string `json:"winning_path"` // absolute path of the winning scope's skill dir
	WinningScope  string `json:"winning_scope"`
	WinningNS     string `json:"winning_ns"`
	ShadowedPath  string `json:"shadowed_path"`
	ShadowedScope string `json:"shadowed_scope"`
	ShadowedNS    string `json:"shadowed_ns"`
}

// SkipEntry records a skill that was skipped during ListAll because its
// SKILL.md failed lenient validation. Story 47.2 AC7.
type SkipEntry struct {
	Path   string `json:"path"`   // absolute path to the offending SKILL.md directory
	Reason string `json:"reason"` // e.g. "missing description", "yaml parse error: ..."
}

// LenientWarning records a non-fatal SKILL.md issue surfaced by the loader
// (e.g. name mismatch with parent dir, name too long). The skill is still
// loaded. Story 47.2 AC6.
type LenientWarning struct {
	Path   string `json:"path"`   // absolute path to the offending SKILL.md directory
	Field  string `json:"field"`  // e.g. "name", "description"
	Reason string `json:"reason"` // short categorical reason
	Detail string `json:"detail"` // human-readable details
}

// LoadDiagnostics is the aggregate of non-fatal diagnostics surfaced by
// Installer.ListAll. The CLI (Story 47.3) renders these to stderr / JSON;
// 47.2 only populates the channel. Story 47.2 AC8.
//
// Story 47.4 AC6: Trust is added as the 4th channel for project-scope trust
// warnings; omitempty preserves backward compatibility with JSON consumers
// authored against the 47.2/47.3 three-channel shape.
//
// Wire shape contract — two coexisting conventions, do NOT unify without
// updating both consumers:
//
//   - `rnix skill list --json` (Story 47.3 AC10 decision): `diagnostics` is
//     ALWAYS present, even at zero-value. List uses the plain struct field
//     and accepts the empty JSON object `{}`.
//   - `rnix skill install --json` / `rnix skill update --json` (Story 47.4
//     AC10 decision): `diagnostics` is omitted entirely when every channel is
//     empty. Install/Update use `*LoadDiagnostics` (pointer + omitempty) plus
//     the IsEmpty() helper to keep the 47.3 install/update wire shape
//     byte-identical for trusted projects.
//
// When adding a new channel here, decide explicitly which wire convention
// each downstream consumer follows; encoding/json's `omitempty` cannot elide
// zero-value structs on its own.
type LoadDiagnostics struct {
	Warnings []ShadowWarning  `json:"warnings,omitempty"`
	Skipped  []SkipEntry      `json:"skipped,omitempty"`
	Lenient  []LenientWarning `json:"lenient,omitempty"`
	Trust    []TrustWarning   `json:"trust,omitempty"`
}

// IsEmpty reports whether every diagnostic channel is nil/empty. Used by the
// install/update JSON renderers to decide whether to attach a non-nil
// pointer for the `diagnostics` key (Story 47.4 AC10).
//
// Defined here so adding a new channel forces a compile-error free update
// in one place — cross-package field enumeration would silently miss it.
func (d LoadDiagnostics) IsEmpty() bool {
	return len(d.Warnings) == 0 &&
		len(d.Skipped) == 0 &&
		len(d.Lenient) == 0 &&
		len(d.Trust) == 0
}

// TrustWarning is emitted by CheckProjectTrust (Story 47.4) when a project
// scope is loaded without an explicit trust marker. The CLI surfaces it as a
// stderr advisory and a JSON `diagnostics.trust` array entry.
//
// Background: see Story 47.4 spec at
// _bmad-output/implementation-artifacts/47-4-trust-check-mvp-warn-only.md
// (epic-47 §Story 47.4) — untrusted repositories can silently inject
// instructions into the agent's context.
//
// Story 47.4 AC6.
type TrustWarning struct {
	ProjectDir      string   `json:"project_dir"`
	SkillsRootPaths []string `json:"skills_root_paths"`
	Reason          string   `json:"reason"`
	Policy          string   `json:"policy"`
	Recommendation  string   `json:"recommendation"`
}
