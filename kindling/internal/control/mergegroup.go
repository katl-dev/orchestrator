package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/mainci"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

func (s *Kindling) recordMergeInterruption(ctx context.Context, o observe.Observation) error {
	n, pr := o.Issue.Number, o.PR.Number
	doc, err := s.store.Load(n)
	if err != nil {
		return err
	}
	head, added := o.PR.Head.SHA, o.MergeQueue.Added
	// A reconcile may have observed the entry before another recorded it.
	// Check again under stepMu before writing the cause or the record.
	for _, r := range doc.PullRequests[pr].Interruptions {
		if r.Matches(head, added) {
			s.sched.Add(n)
			return nil
		}
	}
	cause, err := mainci.Interruption(ctx, s.filer, s.facts, pr, o.InterruptedGroup, o.GroupInterrupted)
	if err != nil {
		return err
	}
	if err := s.store.Edit(n, func(d *issue.Document) {
		d.EditPR(pr, func(p *issue.PullRequestRecords) {
			p.Interruptions = append(p.Interruptions, issue.MergeInterruption{Head: head, Added: added, Group: o.InterruptedGroup, Cause: cause})
		})
	}); err != nil {
		return err
	}
	s.sched.Add(n)
	return nil
}
