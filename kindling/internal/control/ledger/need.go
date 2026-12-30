package ledger

import (
	"regexp"
	"slices"
	"strconv"
)

const (
	NeedEnvironment  = "environment"
	NeedHandover     = "handover"
	NeedPrerequisite = "prerequisite"
	NeedDesign       = "design"
	NeedSplit        = "split"
	NeedMaintainer   = "maintainer"
)

// Need records why an attempt stopped.
//
// Deliberate duplication: kindling/roles/planner.md and kindling/roles/triager.md
// also describe the first part and remainder of a split request. Generate the
// shared field descriptions from one definition if changes to the split fields
// leave the Go comments and role instructions out of sync.
type Need struct {
	Kind     string   `json:"kind"`            // environment, handover, prerequisite, design, split or maintainer
	Summary  string   `json:"summary"`         // one line, at most 120 characters (split: the first part's title)
	What     string   `json:"what"`            // what is missing and what was tried (handover: approaches and failures, split: first part with its Done-when)
	Why      string   `json:"why"`             // why this attempt cannot provide it (handover: conclusions, split: why the parts can land separately)
	Issue    int      `json:"issue"`           // the issue that provides it, or 0
	Tools    []string `json:"tools"`           // environment: command names expected on PATH
	State    string   `json:"state"`           // handover: what in the worktree works, what fails and how to show it. Split: what remains on the source issue
	Suggest  string   `json:"suggest"`         // handover: retry, design or split
	Category string   `json:"category"`        // maintainer: as Statement.Category
	Scope    string   `json:"scope,omitempty"` // requirement: local or reserved
	Do       string   `json:"do"`              // maintainer: the steps
	Built    bool     `json:"built"`           // handover: kindling composed it, because the agent gave none
}

var (
	blockedBySummary = regexp.MustCompile(`^Blocked by #\d+(, #\d+)*:`)
	issueNumber      = regexp.MustCompile(`#(\d+)`)
)

// NamedIssues are the issues the need says provide what it lacks: its Issue and
// the numbers in a summary of the form "Blocked by #N, #M:", without the issue
// that stopped.
func (n Need) NamedIssues(self int) []int {
	var list []int
	if prefix := blockedBySummary.FindString(n.Summary); prefix != "" {
		for _, m := range issueNumber.FindAllStringSubmatch(prefix, -1) {
			if v, err := strconv.Atoi(m[1]); err == nil {
				list = append(list, v)
			}
		}
	}
	return slices.DeleteFunc(mergeBlockers(list, n.Issue), func(v int) bool { return v == 0 || v == self })
}

// mergeBlockers combines the list with any legacy singular fields, preserving
// order and treating zero as unset only for the singular fields.
func mergeBlockers(list []int, legacy ...int) []int {
	var blockers []int
	for _, n := range legacy {
		if n != 0 && !slices.Contains(blockers, n) {
			blockers = append(blockers, n)
		}
	}
	for _, n := range list {
		if !slices.Contains(blockers, n) {
			blockers = append(blockers, n)
		}
	}
	return blockers
}
