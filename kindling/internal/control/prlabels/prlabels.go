// Package prlabels owns the descriptive labels kindling writes on a pull
// request: the copies of its issue's labels and priority, and the mark that it
// changes kindling's own paths. It records each copy so that it removes only
// what it added, and writes nothing while the issue is held or the pull request
// may be disposed of. Stage labels belong to stage, and when to run a pass to
// its caller.
package prlabels

import (
	"context"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// MaintainerMerge shows on a pull request that it changes kindling, so it
// merges only once the maintainer approves it. Kindling writes it from the
// changed paths and never decides anything from it.
const MaintainerMerge = "kindling/maintainer-merge"

type hub interface {
	AddLabel(ctx context.Context, n int, label string) error
	RemoveLabel(ctx context.Context, n int, label string) error
	IssueEvents(ctx context.Context, n int) ([]github.IssueEvent, error)
}

type store interface {
	Edit(n int, edit func(*issue.Document)) error
}

// Labels keeps a pull request's labels current.
type Labels struct {
	gh     hub
	store  store
	issues func() config.Issues
	self   func() string // kindling's login, empty while unknown
}

// New returns Labels writing through gh.
func New(gh hub, store store, issues func() config.Issues, self func() string) *Labels {
	return &Labels{gh: gh, store: store, issues: issues, self: self}
}

// Show makes the maintainer mark agree with the pull request's changed paths,
// then mirrors the issue's labels.
func (l *Labels) Show(ctx context.Context, o observe.Observation) error {
	if err := l.showMaintainerMerge(ctx, o); err != nil {
		return err
	}
	return l.Mirror(ctx, o)
}

// Both writes are already-set safe.
func (l *Labels) showMaintainerMerge(ctx context.Context, o observe.Observation) error {
	if !writable(o) {
		return nil
	}
	labelled := o.PR.HasLabel(MaintainerMerge)
	switch {
	case len(o.Own) > 0 && !labelled:
		return l.gh.AddLabel(ctx, o.PR.Number, MaintainerMerge)
	case len(o.Own) == 0 && labelled:
		return l.gh.RemoveLabel(ctx, o.PR.Number, MaintainerMerge)
	}
	return nil
}

// Labels are written only on an open PR of an open, unheld issue, and not
// while a decision may dispose of the pull request.
func writable(o observe.Observation) bool {
	if o.Issue.State != "open" || o.Held() || o.PR == nil || o.PR.State != "open" {
		return false
	}
	last := o.Ledger.Last()
	decision, _ := o.PendingClosure()
	return decision == nil && (last == nil || last.Triage == nil || !last.Triage.Replans())
}

// Mirror projects the issue's descriptive labels onto its PR. Each
// repeat reads the PR membership and the store. Record the intent before
// adding a copy so a lost response can be recovered. Before removing a label,
// confirm from its latest labeled event that kindling added it. Drop the
// record after removal, observed absence or history without such confirmation.
func (l *Labels) Mirror(ctx context.Context, o observe.Observation) error {
	if !writable(o) {
		return nil
	}
	issues := l.issues()
	desired := issue.AreaLabels(o.Issue)
	for _, label := range []string{issue.LabelTask, issue.LabelEpic, issue.LabelBug, issues.DesignLabel, issues.DesignKind, issues.SpikeLabel} {
		if label != "" && o.Issue.HasLabel(label) && !strings.HasPrefix(label, "kindling/") &&
			!strings.HasPrefix(label, issue.LabelPriorityPrefix) && !slices.Contains(desired, label) {
			desired = append(desired, label)
		}
	}
	for _, label := range desired {
		if o.PR.HasLabel(label) {
			continue
		}
		if !slices.Contains(o.LabelCopies, label) {
			if err := l.store.Edit(o.Issue.Number, func(d *issue.Document) {
				d.EditPR(o.PR.Number, func(p *issue.PullRequestRecords) { p.Labels = append(p.Labels, label) })
			}); err != nil {
				return err
			}
		}
		if err := l.gh.AddLabel(ctx, o.PR.Number, label); err != nil {
			return err
		}
	}
	var latestLabelActors map[string]string
	for _, label := range o.LabelCopies {
		if slices.Contains(desired, label) {
			continue
		}
		if o.PR.HasLabel(label) {
			if latestLabelActors == nil {
				events, err := l.gh.IssueEvents(ctx, o.PR.Number)
				if err != nil {
					return err
				}
				latestLabelActors = make(map[string]string)
				// Events arrive oldest first. The last add identifies the
				// actor responsible for the current membership.
				for _, event := range events {
					if event.Event == "labeled" {
						latestLabelActors[event.Label.Name] = event.Actor.Login
					}
				}
			}
			if self := l.self(); self != "" && latestLabelActors[label] == self {
				if err := l.gh.RemoveLabel(ctx, o.PR.Number, label); err != nil {
					return err
				}
			}
		}
		if err := l.store.Edit(o.Issue.Number, func(d *issue.Document) {
			d.EditPR(o.PR.Number, func(p *issue.PullRequestRecords) {
				p.Labels = slices.DeleteFunc(p.Labels, func(have string) bool { return have == label })
			})
		}); err != nil {
			return err
		}
	}

	// Priority is wholly owned by the projection, including labels added by
	// hand. Remove a stale option before adding the new one.
	// REST may leave field names unresolved after a failed lookup. Until
	// the Priority field can be identified, an unnamed selection is not
	// evidence that the priority was cleared.
	if o.Issue.FieldOption(issue.PriorityField) == "" && slices.ContainsFunc(o.Issue.FieldValues, func(v github.IssueFieldValue) bool {
		return v.FieldName == "" && v.Option != nil
	}) {
		return nil
	}
	want := backlog.ExplicitPriority(o.Issue)
	for option := backlog.P3; option <= backlog.P0; option++ {
		label := issue.LabelPriorityPrefix + option.Option()
		if option != want && o.PR.HasLabel(label) {
			if err := l.gh.RemoveLabel(ctx, o.PR.Number, label); err != nil {
				return err
			}
		}
	}
	if want != backlog.Unprioritised {
		label := issue.LabelPriorityPrefix + want.Option()
		if !o.PR.HasLabel(label) {
			return l.gh.AddLabel(ctx, o.PR.Number, label)
		}
	}
	return nil
}
