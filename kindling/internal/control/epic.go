package control

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The cases kindling reports on epics and their parents. It repairs none of
// them.
const (
	problemEpicPR        = "an epic has an open pull request from kindling"
	problemClosedEpic    = "an epic is closed while a sub-issue is open"
	problemNotEpicParent = "an issue that is not an epic has sub-issues"
	problemNoDoneWhen    = "an open epic has no " + doneWhenHeading
	problemNoAcceptance  = "an open epic with sub-issues has no acceptance task"
)

// Report is one case of epics gone wrong that kindling names and leaves alone.
type Report struct {
	Issue   int    `json:"issue"`
	Problem string `json:"problem"`
}

// EpicState is one open epic.
type EpicState struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Empty  bool   `json:"empty"` // it has no sub-issues
}

// acceptsRE matches the line that names a sub-issue as the acceptance task of
// epic n.
func acceptsRE(n int) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`(?m)^\*\*Accepts:\*\* #%d[ \t\r]*$`, n))
}

// keepEpics makes the type of each open issue kindling admits decide its epic
// labels, and works out what to report about epics. An issue of type Epic gets
// labelEpic and loses every other kind/ label. An untyped issue labelled
// labelEpic gets the type. labelEpic on an issue of another type is removed.
// Nothing else is written.
//
// A repeat is detected by reading the listing first: each write is decided
// from it and skipped when the issue already matches. The type write is
// verified from its response, because GitHub drops a type it will not set
// without an error. A failed write is logged and the pass goes on; the next
// pass repeats it from a fresh listing.
func (s *Kindling) keepEpics(ctx context.Context, withPR map[int]bool) error {
	all, err := s.gh.OpenIssues(ctx, nil)
	if err != nil {
		return err
	}
	open := map[int]github.Issue{}
	for _, i := range all {
		if s.selects(i) {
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
		switch {
		case isEpic(i):
			epics = append(epics, EpicState{Number: n, Title: i.Title, Empty: i.SubIssues.Total == 0})
			if withPR[n] {
				report(n, problemEpicPR)
			}
			if !hasDoneWhen(i.Body) {
				report(n, problemNoDoneWhen)
			}
			if i.SubIssues.Total > 0 && !s.hasAcceptance(ctx, i) {
				report(n, problemNoAcceptance)
			}
		case i.SubIssues.Total > 0:
			report(n, problemNotEpicParent)
		}

		p := s.gh.ParentOf(i)
		if _, listed := open[p]; p == 0 || listed {
			continue
		}
		parent, read := closedParents[p]
		if !read {
			if parent, err = s.gh.Issue(ctx, p); err != nil {
				s.log.Error("read parent", "issue", n, "parent", p, "err", err)
				continue
			}
			closedParents[p] = parent
		}
		if parent.State == "closed" && isEpic(parent) && s.selects(parent) {
			report(p, problemClosedEpic)
		}
	}

	epicOf := map[int]int{}
	for n, i := range open {
		seen := map[int]bool{n: true}
		for p := s.gh.ParentOf(i); p != 0 && !seen[p]; {
			seen[p] = true
			a, listed := open[p]
			if !listed {
				break
			}
			if isEpic(a) {
				epicOf[n] = p
				break
			}
			p = s.gh.ParentOf(a)
		}
	}

	sorted := slices.SortedFunc(maps.Keys(reports), func(a, b Report) int {
		if a.Issue != b.Issue {
			return a.Issue - b.Issue
		}
		return strings.Compare(a.Problem, b.Problem)
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range sorted {
		if !slices.Contains(s.reports, r) {
			s.log.Warn("epic problem", "issue", r.Issue, "problem", r.Problem)
		}
	}
	s.epicOf, s.epics, s.reports = epicOf, epics, sorted
	return nil
}

// alignEpic makes issue i's type and labels agree, as keepEpics says, and
// returns i with the type it has afterwards.
func (s *Kindling) alignEpic(ctx context.Context, i github.Issue) github.Issue {
	switch {
	case i.Type == nil && i.HasLabel(labelEpic):
		set, err := s.gh.SetIssueType(ctx, i.Number, typeEpic)
		if err != nil {
			s.log.Error("set issue type", "issue", i.Number, "err", err)
			return i
		}
		if !isEpic(set) {
			s.log.Error(fmt.Sprintf("issue type %s was not set on #%d; kindling's GitHub sign-in needs push access to set an issue's type", typeEpic, i.Number))
			return i
		}
		i.Type = set.Type
		s.alignEpicLabels(ctx, i)
	case isEpic(i):
		s.alignEpicLabels(ctx, i)
	case i.HasLabel(labelEpic):
		if err := s.gh.RemoveLabel(ctx, i.Number, labelEpic); err != nil {
			s.log.Error("remove label", "issue", i.Number, "label", labelEpic, "err", err)
		}
	}
	return i
}

// alignEpicLabels gives epic i labelEpic and takes its other kind/ labels off.
func (s *Kindling) alignEpicLabels(ctx context.Context, i github.Issue) {
	if !i.HasLabel(labelEpic) {
		if err := s.gh.AddLabel(ctx, i.Number, labelEpic); err != nil {
			s.log.Error("add label", "issue", i.Number, "label", labelEpic, "err", err)
			return
		}
	}
	for _, l := range slices.Clone(i.Labels) {
		if l.Name == labelEpic || !strings.HasPrefix(l.Name, "kind/") {
			continue
		}
		if err := s.gh.RemoveLabel(ctx, i.Number, l.Name); err != nil {
			s.log.Error("remove label", "issue", i.Number, "label", l.Name, "err", err)
			return
		}
	}
}

// hasAcceptance reports whether one of epic's sub-issues, open or closed, names
// it as the one it accepts. A sub-issue list that cannot be read counts as
// having one, so a failed read reports nothing.
func (s *Kindling) hasAcceptance(ctx context.Context, epic github.Issue) bool {
	subs, err := s.gh.SubIssues(ctx, epic.Number)
	if err != nil {
		s.log.Error("list sub-issues", "issue", epic.Number, "err", err)
		return true
	}
	re := acceptsRE(epic.Number)
	return slices.ContainsFunc(subs, func(sub github.Issue) bool { return re.MatchString(sub.Body) })
}
