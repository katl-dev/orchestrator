package control

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type unworkedKind string

const (
	unworkedExcluded   unworkedKind = "excluded"
	unworkedUnadmitted unworkedKind = "unadmitted"
	unworkedHeld       unworkedKind = "held"
	unworkedDesign     unworkedKind = "design"
	unworkedUnselected unworkedKind = "unselected"
)

type unworked struct {
	kind     unworkedKind
	label    string
	login    string
	external bool
}

func (u unworked) reason() string {
	switch u.kind {
	case unworkedExcluded:
		return "carries `" + u.label + "`"
	case unworkedUnadmitted:
		return "was opened by @" + u.login + ", whose login is outside the admitted set (kindling and `github.trusted`)"
	case unworkedHeld:
		return "is Action needed"
	case unworkedDesign:
		return "is a design issue without `" + u.label + "`"
	default:
		if u.external {
			return "is in another repository"
		}
		if u.label != "" {
			return "is not selected (it lacks `" + u.label + "`)"
		}
		return "is not selected"
	}
}

func (u unworked) action(n int, direct []int) string {
	switch u.kind {
	case unworkedExcluded:
		return fmt.Sprintf("remove `%s` from #%d", u.label, n)
	case unworkedHeld:
		return fmt.Sprintf("resolve the hold on #%d", n)
	case unworkedUnadmitted:
		return fmt.Sprintf("do #%d by hand", n)
	case unworkedDesign:
		return fmt.Sprintf("add `%s` to #%d", u.label, n)
	default:
		return fmt.Sprintf("remove the blocked-by link to #%d from %s", n, issueRefs(direct))
	}
}

func (s *Kindling) inadmissible(i github.Issue) (unworked, bool) {
	for _, label := range s.config().Issues.Exclude {
		if i.HasLabel(label) {
			return unworked{kind: unworkedExcluded, label: label}, true
		}
	}
	if !s.trusts(i.User.Login) {
		return unworked{kind: unworkedUnadmitted, login: i.User.Login}, true
	}
	return unworked{}, false
}

// classify reports why a blocker cannot be worked, if it cannot.
func (s *Kindling) classify(b github.Issue, local, selected, inFlight, held bool) (unworked, bool) {
	if inFlight {
		return unworked{}, false
	}
	if !local {
		return unworked{kind: unworkedUnselected, external: true}, true
	}
	if why, out := s.inadmissible(b); out {
		return why, true
	}
	cfg := s.config().Issues
	switch {
	case held:
		return unworked{kind: unworkedHeld}, true
	case selected:
		return unworked{}, false
	case b.HasLabel(cfg.DesignKind) && !b.HasLabel(cfg.DesignLabel):
		return unworked{kind: unworkedDesign, label: cfg.DesignLabel}, true
	default:
		missing := slices.DeleteFunc(slices.Clone(cfg.Labels), b.HasLabel)
		return unworked{kind: unworkedUnselected, label: strings.Join(missing, ", ")}, true
	}
}

// DeadEndState describes an unworked blocker and the selected issues it holds up.
type DeadEndState struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
	Action string `json:"action"`
	Holds  []int  `json:"holds"`

	id int64
}

// Line renders the dead end for status and for comparison with the last warning.
func (d DeadEndState) Line() string {
	return fmt.Sprintf("#%d %s: %s; holds up %s; to clear it: %s",
		d.Number, d.Title, d.Reason, issueRefs(d.Holds), d.Action)
}

// CycleState describes a dependency cycle.
type CycleState struct {
	Members []int  `json:"members"`
	Text    string `json:"text"`

	key string
}

func renderCycle(cycle issues.Cycle[int64], nodes map[int64]github.Issue, relation string) CycleState {
	members := make([]int, 0, len(cycle.Members))
	for _, id := range cycle.Members {
		members = append(members, nodes[id].Number)
	}
	slices.Sort(members)
	lines := make([]string, 0, len(cycle.Edges))
	for _, e := range cycle.Edges {
		lines = append(lines, fmt.Sprintf("#%d %s #%d", nodes[e[0]].Number, relation, nodes[e[1]].Number))
	}
	return CycleState{Members: members, Text: strings.Join(lines, "; ")}
}

type stallReport struct {
	deadEnds []DeadEndState
	cycles   []CycleState
	selected int
	ready    bool
	reasons  map[int64]string
}

func (r stallReport) stalled(running int) bool {
	return r.selected > 0 && !r.ready && running == 0
}

// stallsOf uses the graph read by resync. The edges are keyed by issue ID so
// an external blocker cannot be confused with a local issue of the same number.
func (s *Kindling) stallsOf(chosen []github.Issue, local map[int]github.Issue, blockersOf map[int][]github.Issue,
	selected map[int]bool, openPR map[int]*github.PR, running map[int]bool,
) stallReport {
	r := stallReport{reasons: map[int64]string{}}
	var roots []int64
	edges := map[int64][]int64{}
	worked := map[int64]bool{}
	nodes := map[int64]github.Issue{}
	unworkedByID := map[int64]unworked{}
	for _, i := range chosen {
		n := i.Number
		if !selected[n] {
			continue
		}
		r.selected++
		roots = append(roots, i.ID)
		nodes[i.ID] = i
		blockers := blockersOf[n]
		pr := openPR[n]
		onHold := issue.Held(i, pr)
		// A running job or an unheld open PR can progress despite its blockers.
		inProgress := running[n] || (pr != nil && !onHold)
		if !issue.IsParent(i) && !onHold && (pr != nil || len(blockers) == 0) {
			r.ready = true
		}
		for _, b := range blockers {
			bLocal, found := local[b.Number]
			isLocal := found && bLocal.ID == b.ID
			pr := openPR[b.Number]
			onHold := issue.Held(b, pr)
			inFlight := isLocal && (running[b.Number] || (pr != nil && !onHold))
			why, out := s.classify(b, isLocal, selected[b.Number], inFlight, onHold)
			if out {
				unworkedByID[b.ID] = why
				r.reasons[b.ID] = why.reason()
			}
			worked[b.ID] = !out
			if !inProgress {
				edges[i.ID] = append(edges[i.ID], b.ID)
				nodes[b.ID] = b
			}
		}
	}

	numbers := func(ids []int64) []int {
		ns := make([]int, 0, len(ids))
		for _, id := range ids {
			ns = append(ns, nodes[id].Number)
		}
		slices.Sort(ns)
		return ns
	}
	found := issues.FindStalls(roots, edges, worked)
	for _, end := range found.DeadEnds {
		b := nodes[end.Issue]
		r.deadEnds = append(r.deadEnds, DeadEndState{
			Number: b.Number, Title: b.Title, Reason: r.reasons[b.ID],
			Action: unworkedByID[b.ID].action(b.Number, numbers(end.Direct)),
			Holds:  numbers(end.Holds), id: b.ID,
		})
	}
	slices.SortFunc(r.deadEnds, func(a, b DeadEndState) int {
		if c := cmp.Compare(a.Number, b.Number); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	for _, cycle := range found.Cycles {
		row := renderCycle(cycle, nodes, "is blocked by")
		row.key = fmt.Sprint("cycle:", cycle.Members)
		r.cycles = append(r.cycles, row)
	}
	slices.SortFunc(r.cycles, func(a, b CycleState) int { return cmp.Compare(a.Members[0], b.Members[0]) })
	return r
}

// recordStalls publishes a complete report and warns when a rendered entry
// appears or changes. The caller holds mu.
func (s *Kindling) recordStalls(r stallReport) {
	s.stalls = r
	lines := make(map[string]string, len(r.deadEnds)+len(r.cycles))
	for _, d := range r.deadEnds {
		key, line := fmt.Sprint("dead-end:", d.id), d.Line()
		if s.loggedStalls[key] != line {
			s.log.Warn("dead end", "issue", d.Number, "reason", d.Reason, "holds", d.Holds, "action", d.Action)
		}
		lines[key] = line
	}
	for _, c := range r.cycles {
		if s.loggedStalls[c.key] != c.Text {
			s.log.Warn("dependency cycle", "cycle", c.Text)
		}
		lines[c.key] = c.Text
	}
	s.loggedStalls = lines
	stalled := r.stalled(len(s.running))
	if stalled && !s.stalledLogged {
		s.log.Warn("selection stalled", "selected", r.selected)
	}
	s.stalledLogged = stalled
}
