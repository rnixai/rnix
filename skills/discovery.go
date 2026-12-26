package skills

import (
	"log"
	"os"
	"path/filepath"
	"strings"
)

// IsSkillDir reports whether entry of dir may hold a skill: a directory, or a
// link to one. Hidden names never do.
func IsSkillDir(dir string, entry os.DirEntry) bool {
	if strings.HasPrefix(entry.Name(), ".") {
		return false
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return entry.IsDir()
	}
	info, err := os.Stat(filepath.Join(dir, entry.Name()))
	return err == nil && info.IsDir()
}

// SkillDiscovery scans available skills and provides metadata for matching.
type SkillDiscovery struct {
	loader     *SkillLoader
	searchDirs []string
}

// NewSkillDiscovery creates a new SkillDiscovery that scans searchDirs for skills.
// Directories are searched in order; the first occurrence of a skill name wins (shadow resolution).
func NewSkillDiscovery(loader *SkillLoader, searchDirs []string) *SkillDiscovery {
	return &SkillDiscovery{loader: loader, searchDirs: searchDirs}
}

// DiscoverAll scans all search directories for valid skills and returns their metadata.
// Project-level skills shadow global skills with the same name (first directory wins).
// Invalid skills (missing or malformed SKILL.md) are silently skipped.
// A search directory that cannot be read is logged and skipped.
// Returns an empty list (not an error) if no directories exist or all are empty.
func (d *SkillDiscovery) DiscoverAll() ([]SkillInfo, error) {
	seen := make(map[string]bool)
	var result []SkillInfo

	for _, dir := range d.searchDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("[skills] skipping %s: %v", dir, err)
			}
			continue
		}

		for _, entry := range entries {
			if !IsSkillDir(dir, entry) {
				continue
			}

			name := entry.Name()
			if seen[name] {
				continue // already discovered from higher-priority dir
			}

			info, err := d.loader.LoadMetadata(name)
			if err != nil {
				continue // skip invalid skills silently
			}

			seen[name] = true
			result = append(result, *info)
		}
	}

	return result, nil
}
