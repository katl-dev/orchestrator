package issues

import (
	"slices"
	"strings"
)

// RelationLimit is GitHub's maximum number of blocked-by or sub-issue links.
// Closed issues count toward both limits.
const RelationLimit = 100

// IssueRef identifies an issue in a relation, including across repositories.
type IssueRef struct {
	Number     int
	Repository string
}

func (r IssueRef) same(other IssueRef) bool {
	return r.Number == other.Number && strings.EqualFold(r.Repository, other.Repository)
}

// RelationCapacity reports whether a requested relation already exists and
// whether it fits (including an existing relation). Relations must include
// closed issues and any preceding additions in the batch. A limit of zero is
// RelationLimit.
func RelationCapacity(relations []IssueRef, requested IssueRef, limit int) (settled, fits bool) {
	if slices.ContainsFunc(relations, requested.same) {
		return true, true
	}
	return false, len(relations) < relationLimit(limit)
}

func relationLimit(limit int) int {
	if limit == 0 {
		return RelationLimit
	}
	return limit
}

// WithObservedRelations includes earlier verified links that a later read may
// temporarily omit. Visible links count once and neither input is changed.
func WithObservedRelations(relations, observed []IssueRef) []IssueRef {
	combined := relations[:len(relations):len(relations)]
	for _, ref := range observed {
		if !slices.ContainsFunc(combined, ref.same) {
			combined = append(combined, ref)
		}
	}
	return combined
}
