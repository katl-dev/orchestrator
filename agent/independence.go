package agent

import (
	"fmt"
	"slices"
)

// SelectIndependent prefers profiles from another model family than the
// author's and uses the author's family only when no other family can run.
// author is nil when no attempt wrote the work. previous is the role's last
// profile on the same work, or empty. family returns empty for an unresolved
// profile.
//
// The previous profile is kept if listed and eligible for the preference or
// fallback in use. Otherwise the first eligible profile is picked. When the
// author's family is unavailable, the first profile is picked.
func SelectIndependent(profiles []string, author *string, previous string, family func(profile string) string) (string, error) {
	if len(profiles) == 0 {
		return "", fmt.Errorf("no profile is configured")
	}
	if author == nil {
		return profiles[0], nil
	}
	authorFamily := family(*author)
	if authorFamily == "" {
		return profiles[0], nil
	}

	var previousFamily string
	if slices.Contains(profiles, previous) {
		previousFamily = family(previous)
		if previousFamily != "" && previousFamily != authorFamily {
			return previous, nil
		}
	}
	firstResolved := profiles[0]
	foundResolved := false
	for _, profile := range profiles {
		f := family(profile)
		if f == "" {
			continue
		}
		if f != authorFamily {
			return profile, nil
		}
		if !foundResolved {
			firstResolved = profile
			foundResolved = true
		}
	}
	if previousFamily != "" {
		return previous, nil
	}
	return firstResolved, nil
}

// Relation says how a judging profile's model family relates to the author's.
type Relation int

const (
	Independent   Relation = iota // another family, or no attempt wrote the work
	SameFamily                    // the author's family
	AuthorUnknown                 // the author's or the judge's family does not resolve
)

// RelateFamilies compares the judge's model family with the author's.
func RelateFamilies(author *string, judge string, family func(string) string) Relation {
	if author == nil {
		return Independent
	}
	authorFamily, judgeFamily := family(*author), family(judge)
	switch {
	case authorFamily == "" || judgeFamily == "":
		return AuthorUnknown
	case authorFamily == judgeFamily:
		return SameFamily
	default:
		return Independent
	}
}
