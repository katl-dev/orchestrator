package control

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"gopkg.in/yaml.v3"
)

type mergeGroupOutcome struct {
	failed      []github.Job
	interrupted []github.Job
	realFailure bool
}

func (s *Kindling) classifyMergeGroup(ctx context.Context, runs []github.MergeGroupRun) (mergeGroupOutcome, error) {
	var group mergeGroupOutcome
	for _, run := range runs {
		var failed, interrupted []github.Job
		for _, job := range run.Jobs {
			if job.Status != "completed" {
				continue
			}
			switch job.Conclusion {
			case "failure", "action_required":
				failed = append(failed, job)
			case "cancelled", "timed_out":
				interrupted = append(interrupted, job)
			}
		}
		group.failed = append(group.failed, failed...)
		group.interrupted = append(group.interrupted, interrupted...)
		if len(failed) == 0 || group.realFailure {
			continue
		}
		if len(interrupted) == 0 || run.Path == "" || run.HeadSHA == "" {
			group.realFailure = true
			continue
		}
		content, err := s.gh.FileAt(ctx, run.Path, run.HeadSHA)
		switch {
		case github.IsNotFound(err), github.IsRefused(err):
			group.realFailure = true
		case err != nil:
			return mergeGroupOutcome{}, err
		default:
			group.realFailure = !dependentFailures(content, run.Jobs, failed, interrupted)
		}
	}
	return group, nil
}

type workflowJob struct {
	Name  yaml.Node
	Needs yaml.Node
	Uses  yaml.Node
	Steps []struct {
		Uses yaml.Node
	}
}

func dependentFailures(content string, jobs, failed, interrupted []github.Job) bool {
	var workflow struct {
		Jobs map[string]workflowJob
	}
	if err := yaml.Unmarshal([]byte(content), &workflow); err != nil {
		return false
	}
	ids, workflowNames := map[string]string{}, map[string]int{}
	for id, job := range workflow.Jobs {
		name := id
		if job.Name.Kind != 0 {
			if job.Name.ShortTag() != "!!str" || job.Name.Decode(&name) != nil || strings.Contains(name, "${{") {
				continue
			}
		}
		workflowNames[name]++
		ids[name] = id
	}
	runNames := map[string]int{}
	for _, job := range jobs {
		runNames[job.Name]++
	}
	jobID := func(name string) string {
		if workflowNames[name] == 1 && runNames[name] == 1 {
			return ids[name]
		}
		return ""
	}
	interruptedIDs := map[string]bool{}
	for _, job := range interrupted {
		if id := jobID(job.Name); id != "" {
			interruptedIDs[id] = true
		}
	}
	for _, failure := range failed {
		id := jobID(failure.Name)
		job := workflow.Jobs[id]
		if id == "" || job.Uses.Kind != 0 {
			return false
		}
		for _, step := range job.Steps {
			if step.Uses.Kind != 0 {
				return false
			}
		}
		if !needsInterruption(workflow.Jobs, id, interruptedIDs, map[string]bool{}) {
			return false
		}
	}
	return true
}

func needsInterruption(jobs map[string]workflowJob, id string, interrupted, seen map[string]bool) bool {
	if seen[id] {
		return false
	}
	seen[id] = true
	needs := jobs[id].Needs
	var deps []string
	switch needs.ShortTag() {
	case "!!str":
		var dep string
		if err := needs.Decode(&dep); err != nil {
			return false
		}
		deps = []string{dep}
	case "!!seq":
		if err := needs.Decode(&deps); err != nil {
			return false
		}
	}
	for _, dep := range deps {
		if interrupted[dep] || needsInterruption(jobs, dep, interrupted, seen) {
			return true
		}
	}
	return false
}

const mergeInterruptionKey = "merge-interrupted-"

func (s *Kindling) interruptionCause(ctx context.Context, pr int, group string, jobs []github.Job) (int, error) {
	filed, err := s.repositoryDrafts(ctx)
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
		if issue, ok := filed[exact]; ok {
			return issue.Number, nil
		}
		if key == "" {
			key = exact
		}
	}
	var cause int
	for k, issue := range filed {
		if end := strings.LastIndexByte(k, '-'); end >= 0 && prefixes[k[:end+1]] &&
			issue.State == "open" && (cause == 0 || issue.Number < cause) {
			cause = issue.Number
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
	suffix := "\nFind the cause of the interruption and address it.\n\n" + doneWhenHeading + " The affected job completes in a merge group with the fix, or this issue documents why the interruption needs no repository change."
	limit := maxDraftBody - len(neutralise(body.String())) - len(neutralise(suffix))
	s.writeInterruptedJobs(ctx, &body, jobs, limit)
	body.WriteString(suffix)
	// The origin key makes a repeat after a lost create response find the
	// existing issue, including one that has already been closed.
	issue, err := s.createDraft(ctx, 0, "_Filed by kindling from a merge group. See the merge controller in docs/design/control-plane.md._", draft{
		Key:    key,
		Title:  fmt.Sprintf("Investigate %s interruption in the merge queue", jobs[0].Name),
		Body:   body.String(),
		Kind:   draftTask,
		Defect: defectMerged,
	})
	return issue.Number, err
}

func (s *Kindling) recordMergeInterruption(ctx context.Context, o observed) error {
	n, pr := o.issue.Number, o.pr.Number
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	head, added := o.pr.Head.SHA, o.mergeQueue.Added
	// A reconcile may have observed the entry before another recorded it.
	// Check again under stepMu before writing the cause or the record.
	for _, r := range doc.PullRequests[pr].Interruptions {
		if r.matches(head, added) {
			s.queue.add(n)
			return nil
		}
	}
	cause, err := s.interruptionCause(ctx, pr, o.interruptedGroup, o.groupInterrupted)
	if err != nil {
		return err
	}
	if err := s.store.edit(n, func(d *issueDocument) {
		d.editPR(pr, func(p *pullRequestRecords) {
			p.Interruptions = append(p.Interruptions, mergeInterruption{Head: head, Added: added, Group: o.interruptedGroup, Cause: cause})
		})
	}); err != nil {
		return err
	}
	s.queue.add(n)
	return nil
}
