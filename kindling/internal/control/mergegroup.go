package control

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const mergeInterruptionKey = "merge-interrupted-"

func (s *Kindling) interruptionCause(ctx context.Context, pr int, group string, jobs []github.Job) (int, error) {
	filed, err := s.filer.RepositoryDrafts(ctx)
	if err != nil {
		return 0, err
	}
	var key string
	prefixes := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		hash := sha256.Sum256([]byte(job.Name))
		prefix := fmt.Sprintf("%s%x-", mergeInterruptionKey, hash[:4])
		prefixes[prefix] = true
		exact := fmt.Sprintf("%s%d", prefix, job.ID)
		if ghIssue, ok := filed[exact]; ok {
			return ghIssue.Number, nil
		}
		if key == "" {
			key = exact
		}
	}
	var cause int
	for k, ghIssue := range filed {
		if end := strings.LastIndexByte(k, '-'); end >= 0 && prefixes[k[:end+1]] &&
			ghIssue.State == "open" && (cause == 0 || ghIssue.Number < cause) {
			cause = ghIssue.Number
		}
	}
	if cause != 0 {
		return cause, nil
	}

	var body strings.Builder
	fmt.Fprintf(&body, "The merge group for PR #%d was interrupted.\n", pr)
	if group != "" {
		fmt.Fprintf(&body, "\nGroup commit: `%s`.\n", group)
	}
	suffix := "\nFind the cause of the interruption and address it.\n\n" + issue.DoneWhenHeading + " The affected job completes in a merge group with the fix, or this issue documents why the interruption needs no repository change."
	limit := issue.MaxDraftBody - len(issue.Neutralise(body.String())) - len(issue.Neutralise(suffix))
	s.facts.WriteInterruptedJobs(ctx, &body, jobs, limit)
	body.WriteString(suffix)
	// The origin key makes a repeat after a lost create response find the
	// existing issue, including one that has already been closed.
	ghIssue, err := s.filer.Create(ctx, 0, "_Filed by kindling from a merge group. See the merge controller in docs/design/control-plane.md._", issue.Draft{
		Key:    key,
		Title:  fmt.Sprintf("Investigate %s interruption in the merge queue", jobs[0].Name),
		Body:   body.String(),
		Kind:   issue.DraftTask,
		Defect: issue.DefectMerged,
	})
	return ghIssue.Number, err
}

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
	cause, err := s.interruptionCause(ctx, pr, o.InterruptedGroup, o.GroupInterrupted)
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
