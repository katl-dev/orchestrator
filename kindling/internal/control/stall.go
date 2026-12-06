package control

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type dependencyReport struct {
	stalled  bool
	deadEnds []string
	cycles   []string
}

type dependencyWarning struct {
	issue int64
	cycle string
}

type blockerStop struct {
	reason string
	action string // empty for a dead end that requires removing direct links
}

func (s *Kindling) selectionRejection(i github.Issue) blockerStop {
	for _, label := range s.cfg.Issues.Exclude {
		if i.HasLabel(label) {
			return blockerStop{"excluded by " + label, "remove " + label}
		}
	}
	if !s.trusts(i.User.Login) {
		return blockerStop{"author not admitted", "do the issue by hand"}
	}
	return blockerStop{}
}

func issueHeld(i github.Issue) bool {
	return i.HasLabel(labelActionNeeded) || i.HasLabel(labelStuck)
}

func (s *Kindling) classifyBlocker(i github.Issue, external, selected, progressing bool) blockerStop {
	if external {
		return blockerStop{reason: "external issue is not selected"}
	}
	if progressing {
		return blockerStop{}
	}
	if rejected := s.selectionRejection(i); rejected.reason != "" {
		return rejected
	}
	cfg := s.cfg.Issues
	switch {
	case issueHeld(i):
		return blockerStop{"held", "resolve the hold"}
	case selected:
		return blockerStop{}
	case i.HasLabel(cfg.SpikeLabel):
		return blockerStop{"spike", "do the issue by hand"}
	case cfg.DesignLabel != "" && i.HasLabel(cfg.DesignKind) && !i.HasLabel(cfg.DesignLabel):
		return blockerStop{"design issue lacks " + cfg.DesignLabel, "add " + cfg.DesignLabel}
	default:
		return blockerStop{reason: "not selected"}
	}
}

type blockerDetails struct {
	issue github.Issue
	repo  string
	stop  blockerStop
}

func (b blockerDetails) ref() string {
	return fmt.Sprintf("%s#%d", b.repo, b.issue.Number)
}

func (s *Kindling) updateDependencyStatus(chosen []github.Issue, selected, withPR map[int]bool, blockersOf map[int][]github.Issue, complete bool) {
	// Use one snapshot of the running jobs for both the report and the
	// per-issue reasons. Publish a report only after all blocker reads succeed.
	s.mu.Lock()
	defer s.mu.Unlock()

	stalled := len(chosen) > 0 && len(s.running) == 0
	progressing := func(n int) bool { return withPR[n] || s.running[n] != nil }
	adjacency := map[int64][]int64{}
	dead := map[int64]bool{}
	details := map[int64]blockerDetails{}
	numbers := map[int64]int{}
	roots := make([]int64, 0, len(chosen))
	for _, i := range chosen {
		roots = append(roots, i.ID)
		numbers[i.ID] = i.Number
		blockers := blockersOf[i.Number]
		hasPR := withPR[i.Number]
		if !issueHeld(i) && !startBlocked(len(blockers), hasPR) {
			stalled = false
		}

		var names []string
		for _, b := range blockers {
			d, known := details[b.ID]
			if !known {
				repo := s.gh.ExternalIssueRepository(b)
				stop := s.classifyBlocker(b, repo != "", selected[b.Number], progressing(b.Number))
				d = blockerDetails{issue: b, repo: repo, stop: stop}
				details[b.ID] = d
				dead[b.ID] = stop.reason != ""
			}
			if !progressing(i.Number) {
				adjacency[i.ID] = append(adjacency[i.ID], b.ID)
			}

			label := b.Title
			if d.stop.reason != "" {
				label += "; " + d.stop.reason
			}
			names = append(names, fmt.Sprintf("%s (%s)", d.ref(), label))
		}
		if idleUntilUnblocked(i, hasPR) {
			s.setBlocked(i, names)
		}
	}
	if complete {
		s.publishDependencyReport(adjacency, roots, dead, details, numbers, stalled)
	}
}

func (s *Kindling) publishDependencyReport(adjacency map[int64][]int64, roots []int64, dead map[int64]bool, details map[int64]blockerDetails, numbers map[int64]int, stalled bool) {
	cycles, ends := issues.Analyze(adjacency, roots, dead)
	report := dependencyReport{stalled: stalled}
	if stalled && !s.dependencies.stalled {
		s.log.Warn("selection stalled")
	}

	slices.SortFunc(ends, func(a, b issues.DeadEnd[int64]) int {
		x, y := details[a.Issue], details[b.Issue]
		return cmp.Or(cmp.Compare(x.repo, y.repo), cmp.Compare(x.issue.Number, y.issue.Number))
	})
	refs := func(ids []int64) string {
		ns := make([]int, 0, len(ids))
		for _, id := range ids {
			ns = append(ns, numbers[id])
		}
		slices.Sort(ns)
		return issueRefs(ns)
	}
	for _, end := range ends {
		d := details[end.Issue]
		action := d.stop.action
		if action == "" {
			action = "remove the blocked-by link from " + refs(end.Direct)
		}
		line := fmt.Sprintf("%s: %s; holds up %s; %s", d.ref(), d.stop.reason, refs(end.Roots), action)
		report.deadEnds = append(report.deadEnds, line)
		s.warnDependency(dependencyWarning{issue: end.Issue}, line)
	}

	for _, c := range cycles {
		slices.SortFunc(c.Edges, func(a, b issues.Edge[int64]) int {
			return cmp.Or(cmp.Compare(numbers[a.Issue], numbers[b.Issue]), cmp.Compare(numbers[a.Blocker], numbers[b.Blocker]))
		})
	}
	slices.SortFunc(cycles, func(a, b issues.Cycle[int64]) int {
		return cmp.Compare(numbers[a.Edges[0].Issue], numbers[b.Edges[0].Issue])
	})
	for _, c := range cycles {
		edges := make([]string, 0, len(c.Edges))
		for _, edge := range c.Edges {
			edges = append(edges, fmt.Sprintf("#%d is blocked by #%d", numbers[edge.Issue], numbers[edge.Blocker]))
		}
		line := strings.Join(edges, "; ")
		report.cycles = append(report.cycles, line)
		s.warnDependency(dependencyWarning{cycle: fmt.Sprint(c.Members)}, line)
	}
	s.dependencies = report
}

func (s *Kindling) warnDependency(key dependencyWarning, line string) {
	// Keep the last line after the dependency disappears so a later
	// observation of the same condition stays quiet.
	if s.lastDependencyWarning[key] != line {
		s.log.Warn(line)
		s.lastDependencyWarning[key] = line
	}
}
