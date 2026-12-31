package issue

import (
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	LabelTask      = "kind/task"
	LabelEpic      = "kind/epic"
	LabelDuplicate = "duplicate"
	LabelBug       = "bug"

	// LabelNoPlan sends an implementer issue to the implementer without a
	// plan, unless it also carries the risk label. Labels are the only input
	// to that decision.
	LabelNoPlan = "kindling/no-plan"

	// TypeEpic is the issue type of an epic.
	TypeEpic = "Epic"

	// PriorityField is the issue field that holds a priority, and the
	// PriorityP constants are its options. LabelPriorityPrefix begins the
	// labels that drafts may not carry.
	PriorityField       = "Priority"
	PriorityP0          = "p0"
	PriorityP1          = "p1"
	PriorityP2          = "p2"
	PriorityP3          = "p3"
	LabelPriorityPrefix = "priority/"

	// PullRequestField displays the URL of the issue's pull request.
	PullRequestField = "Pull request"
)

// IsEpic reports whether i is an epic: its type says so. The label decides
// nothing.
func IsEpic(i github.Issue) bool {
	return i.Type != nil && i.Type.Name == TypeEpic
}

// IsParent reports whether i is a parent: an epic with a sub-issue. Only a
// parent is decided from its sub-issues and held by them; any other issue with
// sub-issues is worked like one without.
func IsParent(i github.Issue) bool {
	return IsEpic(i) && i.SubIssues.Total > 0
}

// DoneWhen renders the acceptance section of body, or the whole body when it
// lacks acceptance criteria.
func DoneWhen(body string) string {
	if text, ok := issues.Section(body, DoneWhenName); ok {
		return DoneWhenHeading + text
	}
	return strings.TrimSpace(body)
}

// HasDoneWhen reports whether body has acceptance criteria.
func HasDoneWhen(body string) bool {
	return issues.HasSection(body, DoneWhenName)
}

// Ancestor is an issue read by a walk up parent links, with its open blockers.
type Ancestor struct {
	Issue    github.Issue
	Blockers []github.Issue
}

// repositories names the repository an issue belongs to.
type repositories interface {
	RepositoryOf(i github.Issue) string
}

// Ref identifies i across repositories.
func Ref(r repositories, i github.Issue) issues.IssueRef {
	return issues.IssueRef{Number: i.Number, Repository: r.RepositoryOf(i)}
}

// Refs identifies each of members.
func Refs(r repositories, members []github.Issue) []issues.IssueRef {
	refs := make([]issues.IssueRef, len(members))
	for i, member := range members {
		refs[i] = Ref(r, member)
	}
	return refs
}
