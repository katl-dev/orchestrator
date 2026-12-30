// Package selection decides which issues kindling works: who and which labels
// admit an issue, which blockers and ancestors join the work they block, and
// why a blocker never will be worked. It leaves the wait graph and its stall
// report to backlog, and everything about when an issue is looked at to the
// loop.
package selection

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Authors returns the logins that are admitted: kindling's own and the trusted
// ones, each once.
func Authors(self string, trusted []string) []string {
	authors := make([]string, 1, 1+len(trusted))
	authors[0] = self
	for _, login := range trusted {
		if !slices.Contains(authors, login) {
			authors = append(authors, login)
		}
	}
	return authors
}

// Rules is what selection is judged by.
type Rules struct {
	Config     func() *config.Config // the configuration in force, read at each decision
	Trusts     func(login string) bool
	AwaitsKind func(github.Issue) bool // intake has yet to give a hand-opened issue its kind
}

func (r Rules) inadmissible(i github.Issue) (backlog.Unworked, bool) {
	for _, label := range r.Config().Issues.Exclude {
		if i.HasLabel(label) {
			return backlog.Unworked{Kind: backlog.UnworkedExcluded, Label: label}, true
		}
	}
	if !r.Trusts(i.User.Login) {
		return backlog.Unworked{Kind: backlog.UnworkedUnadmitted, Login: i.User.Login}, true
	}
	return backlog.Unworked{}, false
}

// Selects applies admission to both ordinary work and selection exceptions.
func (r Rules) Selects(i github.Issue) bool {
	_, out := r.inadmissible(i)
	return !out
}

// Classify reports why a blocker cannot be worked, if it cannot.
func (r Rules) Classify(b github.Issue, local, selected, inFlight, held bool) (backlog.Unworked, bool) {
	if inFlight {
		return backlog.Unworked{}, false
	}
	if !local {
		return backlog.Unworked{Kind: backlog.UnworkedUnselected, External: true}, true
	}
	if why, out := r.inadmissible(b); out {
		return why, true
	}
	cfg := r.Config().Issues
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

// UnworkedBlockers classifies the blockers of the chosen issues that are
// selected, and returns those that cannot be worked, by issue ID.
func (r Rules) UnworkedBlockers(chosen []github.Issue, local map[int]github.Issue, blockersOf map[int][]github.Issue,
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
			if why, out := r.Classify(b, isLocal, selected[b.Number], inFlight, onHold); out {
				verdicts[b.ID] = why
			}
		}
	}
	return verdicts
}

// SelectsIndependently applies the configured labels to ordinary work.
func (r Rules) SelectsIndependently(i github.Issue) bool {
	cfg := r.Config().Issues
	if i.HasLabel(cfg.SpikeLabel) {
		return false
	}
	if i.HasLabel(cfg.DesignLabel) {
		return backlog.ExplicitPriority(i) != backlog.Unprioritised
	}
	// Even a target without a selection label waits for intake to admit a
	// hand-opened issue by giving it a kind.
	if len(cfg.Labels) == 0 && r.AwaitsKind(i) {
		return false
	}
	return !slices.ContainsFunc(cfg.Labels, func(l string) bool { return !i.HasLabel(l) })
}

// UnverifiedDraft also recognises a create with a lost response, before the
// controller has had a chance to bind its issue number.
func (r Rules) UnverifiedDraft(i github.Issue, m store.Membership) bool {
	if m.Pending[i.Number] {
		return true
	}
	o, err := issue.OriginOf(i, r.Trusts)
	return err == nil && o != nil && m.Origins[o.For][o.DraftKey()]
}

// Poll is what a selection is chosen from.
type Poll struct {
	Open       []github.Issue
	Membership store.Membership
	Lineages   backlog.Lineages
}

// Choose returns the issues to work, by number and in the order chosen.
func (r Rules) Choose(p Poll) (selected map[int]bool, chosen []github.Issue) {
	selected = map[int]bool{}
	pick := func(i github.Issue) {
		if !selected[i.Number] && !p.Lineages.Unreadable[i.Number] && r.Selects(i) && !r.UnverifiedDraft(i, p.Membership) {
			selected[i.Number] = true
			chosen = append(chosen, i)
		}
	}
	for _, i := range p.Open {
		_, joined := p.Membership.Joined[i.Number]
		// An unfinished filing can have installed a blocker on its own
		// home. Resume that operation even if ordinary work would wait.
		if r.SelectsIndependently(i) || joined && issue.IsEpic(i) || p.Membership.Homes[i.Number] {
			pick(i)
		}
	}
	// Designs, spikes and parents that block selected work join the selection. Open
	// ancestors join so they can report their sub-issues and close.
	for k := 0; k < len(chosen); k++ {
		i := chosen[k]
		for _, n := range p.Lineages.BlockedBy[i.Number] {
			b := p.Lineages.Issues[n].Issue
			if b.HasLabel(r.Config().Issues.DesignLabel) || b.HasLabel(r.Config().Issues.SpikeLabel) || issue.IsParent(b) {
				pick(b)
			}
		}
		for _, a := range p.Lineages.Ancestors[i.Number] {
			pick(a.Issue)
		}
	}
	return selected, chosen
}

type subIssueReader interface {
	SubIssues(ctx context.Context, n int) ([]github.Issue, error)
}

// UnworkedSubIssues maps each parent among blockers to its open sub-issues that
// kindling will never work, which is what keeps the parent from closing. cache
// holds the sub-issues already read, by parent.
func UnworkedSubIssues(ctx context.Context, gh subIssueReader, log *slog.Logger, blockers []github.Issue, cache map[int][]github.Issue, selected map[int]bool) map[int][]github.Issue {
	unworked := map[int][]github.Issue{}
	for _, b := range blockers {
		if !issue.IsParent(b) {
			continue
		}
		subs, ok := cache[b.Number]
		if !ok {
			var err error
			if subs, err = gh.SubIssues(ctx, b.Number); err != nil {
				log.Error("list sub-issues", "issue", b.Number, "err", err)
				continue
			}
			cache[b.Number] = subs
		}
		unworked[b.Number] = slices.DeleteFunc(slices.Clone(subs), func(sub github.Issue) bool {
			return sub.State != "open" || issue.IsParent(sub) || selected[sub.Number]
		})
	}
	return unworked
}
