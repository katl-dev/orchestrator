package backlog

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// UnworkedKind is why a blocker cannot be worked.
type UnworkedKind string

const (
	UnworkedExcluded   UnworkedKind = "excluded"
	UnworkedUnadmitted UnworkedKind = "unadmitted"
	UnworkedHeld       UnworkedKind = "held"
	UnworkedDesign     UnworkedKind = "design"
	UnworkedUnselected UnworkedKind = "unselected"
)

// Unworked is the verdict that a blocker cannot be worked.
type Unworked struct {
	Kind     UnworkedKind
	Label    string
	Login    string
	External bool // it is in another repository
}

// Reason says why the blocker cannot be worked.
func (u Unworked) Reason() string {
	switch u.Kind {
	case UnworkedExcluded:
		return "carries `" + u.Label + "`"
	case UnworkedUnadmitted:
		return "was opened by @" + u.Login + ", whose login is outside the admitted set (kindling and `github.trusted`)"
	case UnworkedHeld:
		return "is Action needed"
	case UnworkedDesign:
		return "is a design issue without `" + u.Label + "`"
	default:
		if u.External {
			return "is in another repository"
		}
		if u.Label != "" {
			return "is not selected (it lacks `" + u.Label + "`)"
		}
		return "is not selected"
	}
}

// action says what clears blocker n, which the issues in direct wait on.
func (u Unworked) action(n int, direct []int) string {
	switch u.Kind {
	case UnworkedExcluded:
		return fmt.Sprintf("remove `%s` from #%d", u.Label, n)
	case UnworkedHeld:
		return fmt.Sprintf("resolve the hold on #%d", n)
	case UnworkedUnadmitted:
		return fmt.Sprintf("do #%d by hand", n)
	case UnworkedDesign:
		return fmt.Sprintf("add `%s` to #%d", u.Label, n)
	default:
		return fmt.Sprintf("remove the blocked-by link to #%d from %s", n, issue.NumberList(direct))
	}
}

// DeadEnd describes an unworked blocker and the selected issues it holds up.
type DeadEnd struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
	Action string `json:"action"`
	Holds  []int  `json:"holds"`

	ID int64 `json:"-"` // the blocker's issue ID
}

// Line renders the dead end for status and for comparison with the last warning.
func (d DeadEnd) Line() string {
	return fmt.Sprintf("#%d %s: %s; holds up %s; to clear it: %s",
		d.Number, d.Title, d.Reason, issue.NumberList(d.Holds), d.Action)
}

// Cycle describes a dependency cycle.
type Cycle struct {
	Members []int  `json:"members"`
	Text    string `json:"text"`

	Key string `json:"-"` // identifies the cycle by issue IDs
}

func renderCycle(cycle issues.Cycle[int64], nodes map[int64]github.Issue, relation string) Cycle {
	members := make([]int, 0, len(cycle.Members))
	for _, id := range cycle.Members {
		members = append(members, nodes[id].Number)
	}
	slices.Sort(members)
	lines := make([]string, 0, len(cycle.Edges))
	for _, e := range cycle.Edges {
		lines = append(lines, fmt.Sprintf("#%d %s #%d", nodes[e[0]].Number, relation, nodes[e[1]].Number))
	}
	return Cycle{Members: members, Text: strings.Join(lines, "; ")}
}

// Stalls is what holds up the selected issues of one poll.
type Stalls struct {
	DeadEnds []DeadEnd
	Cycles   []Cycle
	Selected int              // how many issues are selected
	Ready    bool             // some selected issue can progress
	Reasons  map[int64]string // why each unworked blocker is, by issue ID
}

// Stalled reports whether nothing selected can progress and no job runs.
func (r Stalls) Stalled(running int) bool {
	return r.Selected > 0 && !r.Ready && running == 0
}

// FindStalls reports what holds up the chosen issues that are selected.
// verdicts holds the blockers that cannot be worked, by issue ID. The edges are
// keyed by ID too, so an external blocker cannot be confused with a local issue
// of the same number.
func FindStalls(chosen []github.Issue, blockersOf map[int][]github.Issue, selected map[int]bool,
	openPR map[int]*github.PR, running map[int]bool, verdicts map[int64]Unworked,
) Stalls {
	r := Stalls{Reasons: map[int64]string{}}
	var roots []int64
	edges := map[int64][]int64{}
	worked := map[int64]bool{}
	nodes := map[int64]github.Issue{}
	for _, i := range chosen {
		n := i.Number
		if !selected[n] {
			continue
		}
		r.Selected++
		roots = append(roots, i.ID)
		nodes[i.ID] = i
		blockers := blockersOf[n]
		pr := openPR[n]
		onHold := issue.Held(i, pr)
		// A running job or an unheld open PR can progress despite its blockers.
		inProgress := running[n] || (pr != nil && !onHold)
		if !issue.IsParent(i) && !onHold && (pr != nil || len(blockers) == 0) {
			r.Ready = true
		}
		for _, b := range blockers {
			why, out := verdicts[b.ID]
			if out {
				r.Reasons[b.ID] = why.Reason()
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
		r.DeadEnds = append(r.DeadEnds, DeadEnd{
			Number: b.Number,
			Title:  b.Title,
			Reason: r.Reasons[b.ID],
			Action: verdicts[b.ID].action(b.Number, numbers(end.Direct)),
			Holds:  numbers(end.Holds),
			ID:     b.ID,
		})
	}
	slices.SortFunc(r.DeadEnds, func(a, b DeadEnd) int {
		if c := cmp.Compare(a.Number, b.Number); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for _, cycle := range found.Cycles {
		row := renderCycle(cycle, nodes, "is blocked by")
		row.Key = fmt.Sprint("cycle:", cycle.Members)
		r.Cycles = append(r.Cycles, row)
	}
	slices.SortFunc(r.Cycles, func(a, b Cycle) int { return cmp.Compare(a.Members[0], b.Members[0]) })
	return r
}
