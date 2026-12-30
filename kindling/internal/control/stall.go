package control

import (
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Kindling) inadmissible(i github.Issue) (backlog.Unworked, bool) {
	for _, label := range s.config().Issues.Exclude {
		if i.HasLabel(label) {
			return backlog.Unworked{Kind: backlog.UnworkedExcluded, Label: label}, true
		}
	}
	if !s.trusts(i.User.Login) {
		return backlog.Unworked{Kind: backlog.UnworkedUnadmitted, Login: i.User.Login}, true
	}
	return backlog.Unworked{}, false
}

// classify reports why a blocker cannot be worked, if it cannot.
func (s *Kindling) classify(b github.Issue, local, selected, inFlight, held bool) (backlog.Unworked, bool) {
	if inFlight {
		return backlog.Unworked{}, false
	}
	if !local {
		return backlog.Unworked{Kind: backlog.UnworkedUnselected, External: true}, true
	}
	if why, out := s.inadmissible(b); out {
		return why, true
	}
	cfg := s.config().Issues
	switch {
	case held:
		return backlog.Unworked{Kind: backlog.UnworkedHeld}, true
	case selected:
		return backlog.Unworked{}, false
	case b.HasLabel(cfg.DesignKind) && !b.HasLabel(cfg.DesignLabel):
		return backlog.Unworked{Kind: backlog.UnworkedDesign, Label: cfg.DesignLabel}, true
	default:
		missing := slices.DeleteFunc(slices.Clone(cfg.Labels), b.HasLabel)
		return backlog.Unworked{Kind: backlog.UnworkedUnselected, Label: strings.Join(missing, ", ")}, true
	}
}

// unworkedBlockers classifies the blockers of the chosen issues that are
// selected, and returns those that cannot be worked, by issue ID.
func (s *Kindling) unworkedBlockers(chosen []github.Issue, local map[int]github.Issue, blockersOf map[int][]github.Issue,
	selected map[int]bool, openPR map[int]*github.PR, running map[int]bool,
) map[int64]backlog.Unworked {
	verdicts := map[int64]backlog.Unworked{}
	for _, i := range chosen {
		if !selected[i.Number] {
			continue
		}
		for _, b := range blockersOf[i.Number] {
			bLocal, found := local[b.Number]
			isLocal := found && bLocal.ID == b.ID
			pr := openPR[b.Number]
			onHold := issue.Held(b, pr)
			inFlight := isLocal && (running[b.Number] || (pr != nil && !onHold))
			if why, out := s.classify(b, isLocal, selected[b.Number], inFlight, onHold); out {
				verdicts[b.ID] = why
			}
		}
	}
	return verdicts
}

// recordStalls publishes a complete report and warns when a rendered entry
// appears or changes. The caller holds mu.
func (s *Kindling) recordStalls(r backlog.Stalls) {
	s.stalls = r
	lines := make(map[string]string, len(r.DeadEnds)+len(r.Cycles))
	for _, d := range r.DeadEnds {
		key, line := fmt.Sprint("dead-end:", d.ID), d.Line()
		if s.loggedStalls[key] != line {
			s.log.Warn("dead end", "issue", d.Number, "reason", d.Reason, "holds", d.Holds, "action", d.Action)
		}
		lines[key] = line
	}
	for _, c := range r.Cycles {
		if s.loggedStalls[c.Key] != c.Text {
			s.log.Warn("dependency cycle", "cycle", c.Text)
		}
		lines[c.Key] = c.Text
	}
	s.loggedStalls = lines
	stalled := r.Stalled(len(s.running))
	if stalled && !s.stalledLogged {
		s.log.Warn("selection stalled", "selected", r.Selected)
	}
	s.stalledLogged = stalled
}
