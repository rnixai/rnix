package skillpkg

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var skillNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// checkName rejects names that cannot name a skill in the registry. The name
// becomes part of file paths and of the download URL.
func checkName(name string) error {
	if !skillNameRE.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid skill name %q: use letters, digits, '-', '_' and '.'", name)
	}
	return nil
}

// olderVersion reports whether semantic version a comes before b. Versions that
// are not of the form N[.N...][-pre] have no order, so it returns false for them.
func olderVersion(a, b string) bool {
	coreA, preA, okA := splitVersion(a)
	coreB, preB, okB := splitVersion(b)
	if !okA || !okB {
		return false
	}
	for i := range max(len(coreA), len(coreB)) {
		var x, y int
		if i < len(coreA) {
			x = coreA[i]
		}
		if i < len(coreB) {
			y = coreB[i]
		}
		if x != y {
			return x < y
		}
	}
	if preA == "" || preB == "" {
		return preA != "" // 1.0.0-rc < 1.0.0
	}
	return comparePrerelease(preA, preB) < 0
}

func splitVersion(v string) (core []int, pre string, ok bool) {
	v, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), "+")
	v, pre, _ = strings.Cut(v, "-")
	for part := range strings.SplitSeq(v, ".") {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, "", false
		}
		core = append(core, n)
	}
	return core, pre, true
}

func comparePrerelease(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(as), len(bs)) {
		x, errX := strconv.Atoi(as[i])
		y, errY := strconv.Atoi(bs[i])
		c := 0
		switch {
		case errX == nil && errY == nil:
			c = cmp.Compare(x, y)
		case errX == nil:
			c = -1 // numbers come before words
		case errY == nil:
			c = 1
		default:
			c = strings.Compare(as[i], bs[i])
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(as), len(bs))
}
