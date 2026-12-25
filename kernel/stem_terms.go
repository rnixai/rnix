package kernel

import (
	"strings"
	"unicode"
)

// Limits on what intent matching may add to a system prompt. A matched skill
// contributes its whole body to every request of the process, so an unbounded
// match turns a one-line intent into a prompt of 150k tokens.
const (
	// maxStemSkills is the number of skills loaded from a fresh match.
	maxStemSkills = 3
	// maxRememberedStemSkills also leaves room for skills the agent added itself
	// with specialize. Longer remembered lists predate the limit: they are
	// ignored and the intent is matched again.
	maxRememberedStemSkills = 6
	// maxStemSkillBytes bounds the total size of the loaded bodies.
	maxStemSkillBytes = 40 * 1024
	// minStemCoverage is the share of the intent's terms a skill has to cover.
	minStemCoverage = 0.34
	// A term found in more than this share of the skills says nothing about any
	// of them. Only applied once there are enough skills to judge.
	commonTermShare     = 0.3
	commonTermMinSkills = 10
)

// stemStopwords are words that carry no topic. Generic request verbs are
// included: "use", "make" or "help" occur in most skill descriptions.
var stemStopwords = wordSet(`
a about after all also am an and any are as at be been before but by can could
do does for from get give had has have help hi hello how i if in into is it its
just let like make me my need new no not now of on one only or other our out
please say should show so some tell than that the their them then there these they
this those to up us use used user using via want was we what when where which
while who why will with would you your
帮我 请帮 我们 你们 他们 我的 你的 一个 一下 一些 这个 那个 这些 那些 这里 那里
什么 怎么 如何 为什 么样 使用 需要 可以 进行 以及 或者 并且 然后 如果 因为 所以
当前 现在 的是 是否 用户 用于 时使 当要 要用`)

func wordSet(words string) map[string]struct{} {
	set := make(map[string]struct{})
	for w := range strings.FieldsSeq(words) {
		set[w] = struct{}{}
	}
	return set
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// stemTerms extracts the distinct topic terms of a text: words, and for scripts
// written without spaces every pair of adjacent characters.
//
// It is separate from tokenize, whose output is the key of the persisted
// differentiation memory and must not change.
func stemTerms(text string) []string {
	seen := make(map[string]struct{})
	var terms []string
	add := func(t string) {
		if _, stop := stemStopwords[t]; stop {
			return
		}
		if _, dup := seen[t]; dup {
			return
		}
		seen[t] = struct{}{}
		terms = append(terms, t)
	}

	var word, cjk []rune
	flush := func() {
		if len(word) > 1 {
			add(string(word))
		}
		for i := 0; i+1 < len(cjk); i++ {
			add(string(cjk[i : i+2]))
		}
		word, cjk = word[:0], cjk[:0]
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case isCJK(r):
			if len(word) > 0 {
				flush()
			}
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || (len(word) > 0 && (r == '+' || r == '#')):
			if len(cjk) > 0 {
				flush()
			}
			word = append(word, r)
		default:
			flush()
		}
	}
	flush()
	return terms
}
