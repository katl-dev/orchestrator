package agent

import (
	"fmt"
	"slices"
)

// coveredRoles must run in another model family than the work they judge
// (docs/design/roles.md, Independence). The list is fixed here so that
// configuration cannot turn the rule off.
var coveredRoles = []string{"reviewer", "risky-change-reviewer", "architecture", "spike-reviewer", "rechecker"}

// CheckIndependence rejects a role that must differ in family and whose
// configured profiles cannot, whoever the author is. families holds the family
// of each of the role's profiles. Roles the rule does not cover always pass.
func CheckIndependence(role string, families []string) error {
	if !slices.Contains(coveredRoles, role) {
		return nil
	}
	if len(families) == 0 {
		return fmt.Errorf("role %q must list profiles from at least two model families, and lists no families", role)
	}
	for _, f := range families[1:] {
		if f != families[0] {
			return nil
		}
	}
	return fmt.Errorf("role %q must list profiles from at least two model families, and lists only %q", role, families[0])
}

// SelectIndependent picks the profile for a role that must differ in family
// from the author of the work it judges. author is the profile that wrote it,
// or nil when no attempt did, and previous is the role's last profile on the
// same work, or empty. family returns a profile's model family, or empty when
// the profile cannot be resolved.
//
// previous is kept while it stays eligible; otherwise the first eligible
// profile is picked. Without an author, that choice is the first profile. An
// unresolvable author or a list with no eligible profile is an error: there is
// no fallback to the author's family.
func SelectIndependent(profiles []string, author *string, previous string, family func(profile string) string) (string, error) {
	if author == nil {
		if len(profiles) == 0 {
			return "", fmt.Errorf("no profile is configured")
		}
		return profiles[0], nil
	}
	authorFamily := family(*author)
	if authorFamily == "" {
		return "", fmt.Errorf("the model family of the author's profile %q cannot be resolved", *author)
	}
	eligible := func(p string) bool {
		f := family(p)
		return f != "" && f != authorFamily
	}
	if slices.Contains(profiles, previous) && eligible(previous) {
		return previous, nil
	}
	if i := slices.IndexFunc(profiles, eligible); i >= 0 {
		return profiles[i], nil
	}
	return "", fmt.Errorf("no configured profile differs in model family from %q, the family of the author's profile %q", authorFamily, *author)
}
