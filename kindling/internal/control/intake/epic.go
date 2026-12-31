package intake

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The cases kindling reports on epics and their parents. It repairs none of
// them.
const (
	problemEpicPR     = "an epic has an open pull request from kindling"
	problemClosedEpic = "an epic is closed while a sub-issue is open"
	problemNoDoneWhen = "an open epic has no " + issue.DoneWhenHeading
)

// Report is one case of epics gone wrong that kindling names and leaves alone.
type Report struct {
	Issue   int    `json:"issue"`
	Problem string `json:"problem"`
}

// EpicState is one open epic.
type EpicState struct {
	Number   int    `json:"number"`
	Title    string `json:"title"`
	Empty    bool   `json:"empty"` // it has no sub-issues
	Parent   int    `json:"parent"`
	Children int    `json:"children"`
}

// KeepEpics makes the type of each open issue kindling admits decide its epic
// labels, and works out what to report about epics. An issue of type Epic gets
// issue.LabelEpic and loses every other kind/ label. An untyped issue labelled
// issue.LabelEpic gets the type. issue.LabelEpic on an issue of another type is removed.
// Nothing else is written. It returns the open epics and the reports, ordered
// by issue and problem.
//
// A repeat is detected by reading the listing first: each write is decided
// from it and skipped when the issue already matches. The type write is
// verified from its response, because GitHub drops a type it will not set
// without an error. A failed write is logged and the pass goes on; the next
// pass repeats it from a fresh listing.
func (s *Intake) KeepEpics(ctx context.Context, withPR map[int]bool) ([]EpicState, []Report, error) {
	all, err := s.d.GitHub.OpenIssues(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	open := map[int]github.Issue{}
	for _, i := range all {
		if s.d.Selects(i) {
			open[i.Number] = i
		}
	}

	for _, n := range slices.Sorted(maps.Keys(open)) {
		open[n] = s.alignEpic(ctx, open[n])
	}

	reports := map[Report]bool{}
	report := func(n int, problem string) { reports[Report{n, problem}] = true }
	closedParents := map[int]github.Issue{} // read once per pass
	var epics []EpicState
	for _, n := range slices.Sorted(maps.Keys(open)) {
		i := open[n]
		p := s.d.GitHub.ParentOf(i)
		switch {
		case issue.IsEpic(i):
			epics = append(epics, EpicState{
				Number:   n,
				Title:    i.Title,
				Empty:    i.SubIssues.Total == 0,
				Parent:   p,
				Children: i.SubIssues.Total,
			})
			if withPR[n] {
				report(n, problemEpicPR)
			}
			if !issue.HasDoneWhen(i.Body) {
				report(n, problemNoDoneWhen)
			}
		}

		if _, listed := open[p]; p == 0 || listed {
			continue
		}
		parent, read := closedParents[p]
		if !read {
			if parent, err = s.d.GitHub.Issue(ctx, p); err != nil {
				s.d.Log.Error("read parent", "issue", n, "parent", p, "err", err)
				continue
			}
			closedParents[p] = parent
		}
		if parent.State == "closed" && issue.IsEpic(parent) && s.d.Selects(parent) {
			report(p, problemClosedEpic)
		}
	}

	sorted := slices.SortedFunc(maps.Keys(reports), func(a, b Report) int {
		if a.Issue != b.Issue {
			return a.Issue - b.Issue
		}
		return strings.Compare(a.Problem, b.Problem)
	})
	return epics, sorted, nil
}

// alignEpic makes issue i's type and labels agree, as KeepEpics says, and
// returns i with the type it has afterwards.
func (s *Intake) alignEpic(ctx context.Context, i github.Issue) github.Issue {
	switch {
	case i.Type == nil && i.HasLabel(issue.LabelEpic):
		set, err := s.d.GitHub.SetIssueType(ctx, i.Number, issue.TypeEpic)
		if err != nil {
			s.d.Log.Error("set issue type", "issue", i.Number, "err", err)
			return i
		}
		if !issue.IsEpic(set) {
			s.d.Log.Error(fmt.Sprintf("issue type %s was not set on #%d; kindling's GitHub sign-in needs push access to set an issue's type", issue.TypeEpic, i.Number))
			return i
		}
		i.Type = set.Type
		s.alignEpicLabels(ctx, i)
	case issue.IsEpic(i):
		s.alignEpicLabels(ctx, i)
	case i.HasLabel(issue.LabelEpic):
		if err := s.d.GitHub.RemoveLabel(ctx, i.Number, issue.LabelEpic); err != nil {
			s.d.Log.Error("remove label", "issue", i.Number, "label", issue.LabelEpic, "err", err)
		}
	}
	return i
}

// alignEpicLabels gives epic i issue.LabelEpic and takes its other kind/ labels off.
func (s *Intake) alignEpicLabels(ctx context.Context, i github.Issue) {
	if !i.HasLabel(issue.LabelEpic) {
		if err := s.d.GitHub.AddLabel(ctx, i.Number, issue.LabelEpic); err != nil {
			s.d.Log.Error("add label", "issue", i.Number, "label", issue.LabelEpic, "err", err)
			return
		}
	}
	for _, l := range slices.Clone(i.Labels) {
		if l.Name == issue.LabelEpic || !strings.HasPrefix(l.Name, "kind/") {
			continue
		}
		if err := s.d.GitHub.RemoveLabel(ctx, i.Number, l.Name); err != nil {
			s.d.Log.Error("remove label", "issue", i.Number, "label", l.Name, "err", err)
			return
		}
	}
}
