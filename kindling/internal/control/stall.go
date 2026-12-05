package control

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type notWorkedKind string

const (
	notWorkedExcluded   notWorkedKind = "excluded"
	notWorkedUnadmitted notWorkedKind = "unadmitted"
	notWorkedHeld       notWorkedKind = "held"
	notWorkedSpike      notWorkedKind = "spike"
	notWorkedDesign     notWorkedKind = "design"
	notWorkedUnselected notWorkedKind = "unselected"
	notWorkedExternal   notWorkedKind = "external"
)

// notWorked is why kindling does not work an open issue. It is the one
// derivation of that, shared by the "blocked by" reason and the dead-end
// report.
type notWorked struct {
	kind   notWorkedKind
	number int
	label  string // excluded: the label; design: the label it lacks; unselected: the labels it lacks
	author string // unadmitted
	repo   string // external: the issue's repository
}

func (w notWorked) reason() string {
	switch w.kind {
	case notWorkedExternal:
		return "is in another repository, which kindling does not work"
	case notWorkedExcluded:
		return "carries `" + w.label + "`, which keeps kindling off it"
	case notWorkedUnadmitted:
		return "was opened by @" + w.author + ", whose text kindling does not give a model (`issues.authors`)"
	case notWorkedHeld:
		return "is Action needed"
	case notWorkedSpike:
		return "is a spike, and kindling does not work spikes yet"
	case notWorkedDesign:
		return "is a design issue without `" + w.label + "`"
	}
	return "lacks `" + w.label + "` and is not a design issue"
}

// action is the one step that clears the dead end. direct are the issues that
// record it as blocking them.
func (w notWorked) action(direct []int) string {
	switch w.kind {
	case notWorkedExternal:
		return fmt.Sprintf("do `%s#%d` by hand and close it", w.repo, w.number)
	case notWorkedExcluded:
		return fmt.Sprintf("remove `%s` from #%d", w.label, w.number)
	case notWorkedUnadmitted, notWorkedSpike:
		return fmt.Sprintf("do #%d by hand and close it", w.number)
	case notWorkedHeld:
		return fmt.Sprintf("resolve the hold on #%d and remove its label", w.number)
	case notWorkedDesign:
		return fmt.Sprintf("add `%s` to #%d", w.label, w.number)
	}
	return fmt.Sprintf("remove the blocked-by link from #%d on %s", w.number, issueRefs(direct))
}

// unselected returns why the selection leaves out an issue that carries the
// required labels, or nil.
func (s *Kindling) unselected(i github.Issue) *notWorked {
	for _, l := range s.cfg.Issues.Exclude {
		if i.HasLabel(l) {
			return &notWorked{kind: notWorkedExcluded, number: i.Number, label: l}
		}
	}
	if !s.trusts(i.User.Login) {
		return &notWorked{kind: notWorkedUnadmitted, number: i.Number, author: i.User.Login}
	}
	return nil
}

// unworked returns why kindling does not work an open issue, or nil when it
// does. selected says whether this pass selected it.
func (s *Kindling) unworked(i github.Issue, selected bool) *notWorked {
	if w := s.unselected(i); w != nil {
		return w
	}
	switch {
	case i.HasLabel(labelActionNeeded) || i.HasLabel(labelStuck):
		return &notWorked{kind: notWorkedHeld, number: i.Number}
	case selected:
		return nil
	case i.HasLabel(s.cfg.Issues.SpikeLabel):
		return &notWorked{kind: notWorkedSpike, number: i.Number}
	case i.HasLabel(s.cfg.Issues.DesignKind) && !i.HasLabel(s.cfg.Issues.DesignLabel):
		return &notWorked{kind: notWorkedDesign, number: i.Number, label: s.cfg.Issues.DesignLabel}
	}
	var missing []string
	for _, l := range s.cfg.Issues.Labels {
		if !i.HasLabel(l) {
			missing = append(missing, l)
		}
	}
	// Nothing keeps it out of the selection: the next pass lists it.
	if len(missing) == 0 {
		return nil
	}
	return &notWorked{kind: notWorkedUnselected, number: i.Number, label: strings.Join(missing, "`, `")}
}

// DeadEndState is what the API reports for one blocker kindling will not work.
type DeadEndState struct {
	Repo   string `json:"repo,omitempty"` // set for a blocker in another repository
	Number int    `json:"number"`
	Title  string `json:"title"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Action string `json:"action"`
	Holds  []int  `json:"holds"`
	Raise  int    `json:"raise,omitempty"` // the issue made Action needed for it, or 0 for none
}

// Name is how the dead end is referred to from the target repository.
func (d DeadEndState) Name() string { return d.Repo + "#" + strconv.Itoa(d.Number) }

// mention is Name for a comment: quoted when external, so that posting it
// writes nothing to the other repository's issue.
func (d DeadEndState) mention() string {
	if d.Repo == "" {
		return d.Name()
	}
	return "`" + d.Name() + "`"
}

// CycleState is what the API reports for one dependency cycle.
type CycleState struct {
	Members []int  `json:"members"`
	Text    string `json:"text"`
}

// stallReport is what one resync found that keeps the selection from
// progressing: runtime state, rebuilt on every pass.
type stallReport struct {
	deadEnds     []DeadEndState
	cycles       []CycleState
	raise        map[int][]Statement // per issue, what it is to be made Action needed with
	blockerNotes map[int]string      // why each unworked blocker is not worked
	roots        int                 // selected issues
	ready        bool                // some selected issue can progress
}

// stallsOf derives the report from what a resync read: the issues it walked,
// which of them it selected, their open blockers and which have an open pull
// request. Blockers gate only the start, so an issue with a pull request has
// no edges. An issue with a job in flight is worked whatever its labels now
// say. A blocker in another repository is always a dead end, and stands in the
// graph under a negative number, so that it is never taken for the local issue
// that shares its number.
func (s *Kindling) stallsOf(listed []github.Issue, selected map[int]bool, blockersOf map[int][]github.Issue, withPR map[int]bool) stallReport {
	r := stallReport{raise: map[int][]Statement{}, blockerNotes: map[int]string{}}
	s.mu.Lock()
	running := maps.Clone(s.running)
	s.mu.Unlock()
	known := map[int]github.Issue{}
	for _, blockers := range blockersOf {
		for _, b := range blockers {
			if b.InRepo(s.cfg.Repo) {
				known[b.Number] = b
			}
		}
	}
	for _, i := range listed {
		known[i.Number] = i
	}

	g := issues.Graph{Blockers: map[int][]int{}, Worked: map[int]bool{}}
	why := map[int]*notWorked{}
	for n, i := range known {
		if running[n] == nil {
			why[n] = s.unworked(i, selected[n])
		}
		g.Worked[n] = why[n] == nil
	}
	external := map[int]github.Issue{} // by graph number
	numbers := map[string]int{}        // graph numbers of external blockers
	node := func(b github.Issue) int {
		if b.InRepo(s.cfg.Repo) {
			return b.Number
		}
		name := strings.ToLower(b.Repository()) + "#" + strconv.Itoa(b.Number)
		if numbers[name] == 0 {
			n := -(len(numbers) + 1)
			numbers[name], external[n] = n, b
			why[n] = &notWorked{kind: notWorkedExternal, number: b.Number, repo: b.Repository()}
		}
		return numbers[name]
	}
	var roots []int
	for _, i := range listed {
		n := i.Number
		if !selected[n] {
			continue
		}
		roots = append(roots, n)
		held := why[n] != nil
		if !held && (withPR[n] || i.Dependencies.BlockedBy == 0) {
			r.ready = true
		}
		for _, b := range blockersOf[n] {
			id := node(b)
			if w := why[id]; w != nil && id > 0 {
				r.blockerNotes[id] = w.reason()
			}
			if !withPR[n] {
				g.Blockers[n] = append(g.Blockers[n], id)
			}
		}
	}
	r.roots = len(roots)

	cycles, ends := issues.Stalls(g, roots)
	for _, c := range cycles {
		links := make([]string, len(c.Edges))
		for k, e := range c.Edges {
			links[k] = fmt.Sprintf("#%d is blocked by #%d", e[0], e[1])
		}
		state := CycleState{Members: c.Members, Text: strings.Join(links, "; ")}
		r.cycles = append(r.cycles, state)
		r.raise[c.Members[0]] = append(r.raise[c.Members[0]], cycleStatement(state))
	}
	for _, d := range ends {
		w := why[d.Number]
		blocker, repo := known[d.Number], ""
		if b, ok := external[d.Number]; ok {
			blocker, repo = b, b.Repository()
		}
		state := DeadEndState{
			Repo: repo, Number: blocker.Number, Title: blocker.Title, Kind: string(w.kind),
			Reason: w.reason(), Action: w.action(d.Direct), Holds: d.Holds,
		}
		// A hold is already the maintainer's notice. Raising it again would
		// hold the issue behind it, which would be raised in turn.
		if w.kind != notWorkedHeld {
			state.Raise = d.Holds[0]
			r.raise[state.Raise] = append(r.raise[state.Raise], s.deadEndStatement(state, blocker, known))
		}
		r.deadEnds = append(r.deadEnds, state)
	}
	return r
}

func deadEndKey(d DeadEndState) string { return "dead-end:" + strings.TrimPrefix(d.Name(), "#") }

func cycleKey(members []int) string {
	ns := make([]string, len(members))
	for i, n := range members {
		ns[i] = strconv.Itoa(n)
	}
	return "cycle:" + strings.Join(ns, ",")
}

// deadEndStatement quotes a title only when its author is admitted: the comment
// is kindling's own, so a model may read all of it.
func (s *Kindling) deadEndStatement(d DeadEndState, blocker github.Issue, known map[int]github.Issue) Statement {
	named := func(n int) string {
		i := known[n]
		if !s.trusts(i.User.Login) {
			return fmt.Sprintf("#%d", n)
		}
		return fmt.Sprintf("#%d (%s)", n, neutralise(i.Title))
	}
	// Another repository's title is never quoted.
	title := d.mention()
	if d.Repo == "" && s.trusts(blocker.User.Login) {
		title = fmt.Sprintf("%s (%s)", title, neutralise(blocker.Title))
	}
	held := make([]string, len(d.Holds))
	for i, n := range d.Holds {
		held[i] = named(n)
	}
	plural := "s"
	if len(d.Holds) == 1 {
		plural = ""
	}
	st := fixedStatement(causeDeadEnd,
		fmt.Sprintf("%s holds up %d selected issue%s and kindling will not work it", d.mention(), len(d.Holds), plural),
		fmt.Sprintf("%s blocks, directly or through other selected issues, each of these, and none can start until it closes: %s.", title, strings.Join(held, ", ")),
		fmt.Sprintf("%s %s.", d.mention(), d.Reason),
		fmt.Sprintf("To clear it, %s. If they are meant to wait for %s as it is, removing the label says so, and kindling does not raise %s again.", d.Action, d.mention(), d.mention()))
	st.Key = deadEndKey(d)
	return st
}

func cycleStatement(c CycleState) Statement {
	refs := issueRefs(c.Members)
	if k := strings.LastIndex(refs, ", "); k >= 0 {
		refs = refs[:k] + " and " + refs[k+2:]
	}
	st := fixedStatement(causeCycle,
		"a dependency cycle among "+refs,
		c.Text+".",
		"Each issue in the cycle waits for another member to close, and kindling never removes a blocked-by link.",
		"Remove the blocked-by link that should not be there. Removing the label instead means the cycle is intended.")
	st.Key = cycleKey(c.Members)
	return st
}

// stalled reports whether no selected issue can progress. The caller holds mu.
func (s *Kindling) stalled() bool {
	return s.stalls.roots > 0 && !s.stalls.ready && len(s.running) == 0
}

// recordStalls keeps a resync's report and logs what is new in it: each dead
// end and cycle once for as long as it reads the same, and a stall each time
// one begins.
func (s *Kindling) recordStalls(r stallReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stalls = r
	logged := map[string]string{}
	for _, c := range r.cycles {
		key := cycleKey(c.Members)
		logged[key] = c.Text
		if s.logged[key] != c.Text {
			s.log.Warn("dependency cycle", "cycle", c.Text)
		}
	}
	for _, d := range r.deadEnds {
		key, holds := deadEndKey(d), issueRefs(d.Holds)
		logged[key] = d.Reason + "|" + holds + "|" + d.Action
		if s.logged[key] != logged[key] {
			s.log.Warn("dead end", "issue", d.Name(), "reason", d.Reason, "holds", holds, "action", d.Action)
		}
	}
	s.logged = logged
	stalled := s.stalled()
	if stalled && !s.stalledLogged {
		s.log.Warn("selection stalled", "selected", r.roots)
	}
	s.stalledLogged = stalled
}

// suspendRaising keeps the last report for status but lets nothing be raised
// from it, until a pass reads the whole graph again.
func (s *Kindling) suspendRaising() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stalls.raise = nil
}

// confirmStall reads the graph again before a stall is raised, because anything
// on the chain may have changed since the report was made. It returns the
// statement for key as the graph now supports it on issue n, or nil.
func (s *Kindling) confirmStall(ctx context.Context, n int, key string) (*Statement, error) {
	g, err := s.readGraph(ctx)
	if err != nil || !g.complete {
		s.suspendRaising()
		return nil, err
	}
	// The answer is taken from this read, since a concurrent resync may replace
	// the stored report with an older one.
	r := s.stallsOf(g.listed, g.selected, g.blockersOf, g.withPR)
	s.recordStalls(r)
	for _, st := range r.raise[n] {
		if st.Key == key {
			return &st, nil
		}
	}
	return nil, nil
}

// stallsFor returns what the latest report would raise on issue n.
func (s *Kindling) stallsFor(n int) []Statement {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.stalls.raise[n])
}

// raisedOn names a key recorded on an issue. The same dead end is raised anew
// on a different issue, so the key alone is not enough.
func raisedOn(n int, key string) string { return strconv.Itoa(n) + " " + key }

// noteRaised remembers which of the issue's stalls its ledger already holds, so
// that a resync does not queue it to learn that again. No decision reads it.
func (s *Kindling) noteRaised(o observed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range o.stalls {
		if o.ledger.raised(st.Key) {
			if s.raisedKeys == nil {
				s.raisedKeys = map[string]bool{}
			}
			s.raisedKeys[raisedOn(o.issue.Number, st.Key)] = true
		}
	}
}

// unraisedStalls returns the issues the latest report has something new to
// raise on, as far as kindling remembers.
func (s *Kindling) unraisedStalls() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ns []int
	for n, sts := range s.stalls.raise {
		if slices.ContainsFunc(sts, func(st Statement) bool { return !s.raisedKeys[raisedOn(n, st.Key)] }) {
			ns = append(ns, n)
		}
	}
	slices.Sort(ns)
	return ns
}
