package memory

import (
	"slices"
	"strings"
)

// BuildMemoryBlock builds the memory section content for system prompt injection.
// Returns empty string if no memory entries exist in either scope.
// Global memory comes first, then project memory, unless memory.inject.order is
// "project_first".
func BuildMemoryBlock(store *MemoryStore, projectDir string) string {
	globalSnap := store.Snapshot("global_memory", "")
	projectSnap := store.Snapshot("memory", projectDir)
	if globalSnap == "" && projectSnap == "" {
		return ""
	}

	var b strings.Builder
	b.WriteString("# Memory\n\nKnowledge accumulated from previous sessions. Use this context but verify against current code state.\n\n")

	var parts []string
	if globalSnap != "" {
		parts = append(parts, "## Global Memory\n\n"+globalSnap+"\n")
	}
	if projectSnap != "" {
		parts = append(parts, "## Project Memory\n\n"+projectSnap+"\n")
	}
	if store.cfg.Inject.Order == "project_first" {
		slices.Reverse(parts)
	}
	b.WriteString(strings.Join(parts, "\n---\n\n"))

	return b.String()
}

// BuildUserProfileBlock builds the user profile section for system prompt injection.
// Returns empty string if no user profile entries exist.
func BuildUserProfileBlock(store *MemoryStore, projectDir string) string {
	userSnap := store.Snapshot("user", projectDir)
	if userSnap == "" {
		return ""
	}

	var b strings.Builder
	b.WriteString("# User Profile\n\nPersonalized context about the current user. Use this to tailor your responses.\n\n")
	b.WriteString(userSnap)
	b.WriteString("\n")
	return b.String()
}
