package observe

import (
	"context"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type mergeGroupOutcome struct {
	failed      []github.Job
	interrupted []github.Job
	realFailure bool
}

func (rd *Reader) classifyMergeGroup(ctx context.Context, runs []github.MergeGroupRun) (mergeGroupOutcome, error) {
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
		content, err := rd.GitHub.FileAt(ctx, run.Path, run.HeadSHA)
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

// workflowJob names every key a summary job may have, including keys no code
// reads. Any other key lands in Other and makes the job's failure real, so
// adding a field here permits its key.
type workflowJob struct {
	Name           yaml.Node
	If             yaml.Node
	Needs          yaml.Node
	RunsOn         yaml.Node `yaml:"runs-on"`
	TimeoutMinutes yaml.Node `yaml:"timeout-minutes"`
	Permissions    yaml.Node
	Steps          yaml.Node
	Other          map[string]yaml.Node `yaml:",inline"`
}

const (
	needsSummaryEnv = `${{ toJSON(needs) }}`
	needsSummaryRun = `jq -e 'all(.[]; .result == "success")' <<<"$NEEDS"`
)

func (j workflowJob) reportsNeedsOnly() bool {
	if len(j.Other) != 0 {
		return false
	}
	var steps []struct {
		ID             yaml.Node
		Name           yaml.Node
		TimeoutMinutes yaml.Node `yaml:"timeout-minutes"`
		Env            map[string]string
		Run            string
		Other          map[string]yaml.Node `yaml:",inline"`
	}
	if err := j.Steps.Decode(&steps); err != nil || len(steps) != 1 {
		return false
	}
	step := steps[0]
	// This command fails when a need did not succeed and reads only need
	// results. A need that failed is also in failed and is judged separately.
	return len(step.Other) == 0 && len(step.Env) == 1 && step.Env["NEEDS"] == needsSummaryEnv &&
		strings.TrimSpace(step.Run) == needsSummaryRun
}

func dependentFailures(content string, jobs, failed, interrupted []github.Job) bool {
	var workflow struct {
		Defaults yaml.Node
		Jobs     map[string]workflowJob
	}
	if err := yaml.Unmarshal([]byte(content), &workflow); err != nil || workflow.Defaults.Kind != 0 {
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
		if id == "" || !workflow.Jobs[id].reportsNeedsOnly() {
			return false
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

func (rd *Reader) observeMergeGroup(ctx context.Context, o *Observation, records []issue.MergeInterruption) error {
	pr, head := o.PR.Number, o.PR.Head.SHA
	first, ownCause := true, false
	recorded := false
	for _, r := range records {
		if r.Matches(head, o.MergeQueue.Added) {
			if first {
				return nil
			}
			if r.Cause == o.Issue.Number {
				ownCause, recorded = true, true
				break
			}
			cause, err := rd.Recorded(ctx, r.Cause)
			if err != nil {
				return err
			}
			if cause.State == "open" {
				o.WaitForInterruption = cause.Number
			}
			return nil
		}
		if r.Head == head {
			first = false
			ownCause = ownCause || r.Cause == o.Issue.Number
		}
	}

	runs, sha, err := rd.GitHub.MergeGroupJobs(ctx, rd.DefaultBranch(), pr, o.MergeQueue.Added)
	if err != nil {
		return err
	}
	group, err := rd.classifyMergeGroup(ctx, runs)
	if err != nil {
		return err
	}
	if len(group.failed) == 0 && len(group.interrupted) == 0 {
		return nil
	}
	// A later base move does not change the routing of a recorded interruption.
	if sha != "" && !recorded {
		behind, err := rd.GitHub.Behind(ctx, rd.DefaultBranch(), sha)
		if err != nil {
			return err
		}
		if behind {
			// A stale group may have failed because of its base. Let the
			// normal queue path try again on the current base.
			rd.Log.Info("re-queueing on the moved default branch", "issue", o.Issue.Number, "pr", pr, "head", issue.ShortSHA(head), "group", sha)
			return nil
		}
	}
	o.GroupInterrupted = group.interrupted
	if group.realFailure {
		o.RealGroupFailures = group.failed
	}
	if group.realFailure || ownCause {
		o.GroupFailed = group.failed
		o.GroupOwnCause = ownCause
		return nil
	}
	o.InterruptedGroup = sha
	return nil
}
