package kernel

import (
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/rnixai/rnix/skills"
)

// StemMatchResult pairs a skill name with its keyword overlap score.
type StemMatchResult struct {
	Name  string
	Score float64
}

// StemMatcher matches intents to skill combinations using keyword analysis.
type StemMatcher struct {
	discoverAll func() ([]skills.SkillInfo, error)
}

// NewStemMatcher creates a StemMatcher using a SkillDiscovery instance.
func NewStemMatcher(discovery *skills.SkillDiscovery) *StemMatcher {
	return &StemMatcher{discoverAll: discovery.DiscoverAll}
}

// NewStemMatcherFromFunc creates a StemMatcher with a custom discovery function (for testing).
func NewStemMatcherFromFunc(discoverFn func() ([]skills.SkillInfo, error)) *StemMatcher {
	return &StemMatcher{discoverAll: discoverFn}
}

// MatchWithScores analyzes the intent and returns skill matches with scores,
// ordered by relevance (descending score).
// Returns an empty list (not an error) if no skills match.
func (m *StemMatcher) MatchWithScores(intent string) ([]StemMatchResult, error) {
	if intent == "" {
		return nil, nil
	}

	allSkills, err := m.discoverAll()
	if err != nil {
		return nil, err
	}

	if len(allSkills) == 0 {
		return nil, nil
	}

	intentTerms := stemTerms(intent)
	if len(intentTerms) == 0 {
		return nil, nil
	}

	nameTerms := make([][]string, len(allSkills))
	skillTerms := make([]map[string]struct{}, len(allSkills))
	frequency := make(map[string]int)
	for i, skill := range allSkills {
		nameTerms[i] = stemTerms(skill.Manifest.Name)
		skillTerms[i] = make(map[string]struct{})
		for _, t := range stemTerms(skill.Manifest.Name + " " + skill.Manifest.Description) {
			skillTerms[i][t] = struct{}{}
			frequency[t]++
		}
	}

	// Terms that occur in many skills do not distinguish them.
	terms := intentTerms[:0:0]
	for _, t := range intentTerms {
		// Pairing adjacent characters also pairs the end of one word with the
		// start of the next. Pairs no skill contains are mostly of that kind.
		if frequency[t] == 0 && isCJK([]rune(t)[0]) {
			continue
		}
		if len(allSkills) >= commonTermMinSkills && float64(frequency[t]) > commonTermShare*float64(len(allSkills)) {
			continue
		}
		terms = append(terms, t)
	}

	inIntent := make(map[string]struct{}, len(intentTerms))
	for _, t := range intentTerms {
		inIntent[t] = struct{}{}
	}

	var matches []StemMatchResult
	for i, skill := range allSkills {
		if score := stemScore(terms, skillTerms[i], nameTerms[i], inIntent); score > 0 {
			matches = append(matches, StemMatchResult{Name: skill.Manifest.Name, Score: score})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Name < matches[j].Name
	})

	return matches, nil
}

// loadStemSkills loads the best matches, given in order of preference, within
// the limits on what matching may add to the prompt. A skill that does not fit
// the remaining size is skipped, as a smaller one after it still may.
func loadStemSkills(names []string, limit int, load func(string) (*skills.SkillInfo, error)) (loaded []*skills.SkillInfo, tooLarge []string) {
	remaining := maxStemSkillBytes
	for _, name := range names {
		if len(loaded) == limit {
			break
		}
		info, err := load(name)
		if err != nil {
			continue
		}
		if len(info.Body) > remaining {
			tooLarge = append(tooLarge, name)
			continue
		}
		remaining -= len(info.Body)
		loaded = append(loaded, info)
	}
	return loaded, tooLarge
}

// AvailableCount returns the number of currently discoverable skills.
func (m *StemMatcher) AvailableCount() (int, error) {
	allSkills, err := m.discoverAll()
	if err != nil {
		return 0, err
	}
	return len(allSkills), nil
}

// Match analyzes the intent and returns skill names ordered by relevance (descending score).
// Returns an empty list (not an error) if no skills match.
func (m *StemMatcher) Match(intent string) ([]string, error) {
	matches, err := m.MatchWithScores(intent)
	if err != nil {
		return nil, err
	}
	result := make([]string, len(matches))
	for i, mr := range matches {
		result[i] = mr.Name
	}
	return result, nil
}

// tokenize splits text into lowercase keyword tokens. It keys the differentiation
// memory; matching uses stemTerms.
// Splits on whitespace, punctuation, and hyphens.
func tokenize(text string) []string {
	text = strings.ToLower(text)
	tokens := strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || r == '-' || r == '_' || unicode.IsPunct(r)
	})
	// Deduplicate
	seen := make(map[string]struct{}, len(tokens))
	result := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, ok := seen[t]; !ok && len(t) > 0 {
			seen[t] = struct{}{}
			result = append(result, t)
		}
	}
	return result
}

// stemScore rates how well a skill fits the intent, from 0 (not at all) to 1.
//
// The score is the share of the intent's terms found in the skill. It counts
// only from minStemCoverage on. A single shared term is enough only when it is
// at least half of the intent and, for a two-term intent, part of the skill's
// name. An intent that contains every word of a multi-word
// skill name is asking for that skill, however long the rest of the text is.
func stemScore(terms []string, skill map[string]struct{}, name []string, inIntent map[string]struct{}) float64 {
	if len(name) > 1 {
		named := true
		for _, t := range name {
			if _, ok := inIntent[t]; !ok {
				named = false
				break
			}
		}
		if named {
			return 1
		}
	}

	var hits int
	var last string
	for _, t := range terms {
		if _, ok := skill[t]; ok {
			hits++
			last = t
		}
	}
	switch {
	case hits == 0:
		return 0
	case hits == 1 && len(inIntent) == 2 && slices.Contains(name, last):
	case hits == 1 && len(inIntent) > 1:
		return 0
	}
	if coverage := float64(hits) / float64(len(terms)); coverage >= minStemCoverage {
		return coverage
	}
	return 0
}
