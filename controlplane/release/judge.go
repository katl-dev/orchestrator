package release

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const (
	followedRetry      = "retry"
	followedBlocker    = "blocker"
	followedAbandon    = "abandon"
	followedSuperseded = "superseded"
)

type RunJudgement struct {
	Refusal    bool             `json:"refusal"`
	Cuts       []logread.LogCut `json:"cuts,omitempty"`
	Generation int64            `json:"generation,omitempty"`
	Answer     string           `json:"answer,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Followed   string           `json:"followed,omitempty"`
	Blocker    int              `json:"blocker,omitempty"`
	Filing     bool             `json:"filing,omitempty"`
}

type preparedJudgement struct {
	job controlplane.Job
	log []byte
}

func (p *preparedJudgement) matches(item string, generation int64) bool {
	return p.job.WorkItem == item && p.job.Generation == generation
}

func (rec storedRelease) leaseItem() string {
	return "release-" + rec.Key
}

func (d Dispatch) failedJobs() []github.WorkflowJob {
	var failed []github.WorkflowJob
	for _, job := range d.Jobs {
		switch job.Conclusion {
		case "success", "skipped", "neutral":
		default:
			failed = append(failed, job)
		}
	}
	return failed
}

func (r reconciler) stepRunFailures(ctx context.Context, cfg target.Config, rec *storedRelease, issue github.Issue, paused bool) (time.Duration, error) {
	if r.leases == nil {
		return 0, nil
	}
	if paused {
		r.leases.WithdrawRelease(rec.leaseItem())
	}
	for i, d := range rec.Dispatches {
		if !d.publish() || !d.Completed || d.Conclusion == "success" || d.Judgement != nil && d.Judgement.Followed != "" {
			continue
		}
		return r.stepRunJudgement(ctx, cfg, rec, i, paused, issue.State == "OPEN" && rec.Abandonment == nil)
	}
	return 0, nil
}

// stepRunJudgement also accepts cut and credential failures. Their callers
// own the actions that follow the verdict.
func (r reconciler) stepRunJudgement(ctx context.Context, cfg target.Config, rec *storedRelease, index int, paused, open bool) (time.Duration, error) {
	d := rec.Dispatches[index]
	jobs := d.failedJobs()
	if d.Judgement == nil {
		if paused {
			return 0, nil
		}
		d.Judgement = &RunJudgement{
			Refusal: d.publish() && slices.ContainsFunc(jobs, func(job github.WorkflowJob) bool {
				return job.Name == cfg.Release.Publish.DecideJob
			}),
		}
		if d.Retry {
			d.Judgement.Answer, d.Judgement.Reason = "real", "The retry failed."
		}
		if err := r.saveDispatch(ctx, rec, index, d, "workflow failure classified"); err != nil {
			return 0, err
		}
	}
	if !d.Retry {
		if err := r.stepRunJudgeLease(ctx, rec, index, d, jobs, paused); err != nil {
			return 0, err
		}
		d = rec.Dispatches[index]
	}
	if !d.publish() || d.Judgement.Answer == "" || d.Judgement.Followed != "" {
		return 0, nil
	}
	if paused && (!open || !d.Judgement.Filing) {
		return 0, nil
	}
	return r.followJudgement(ctx, cfg, rec, index, d)
}

func (r reconciler) stepRunJudgeLease(ctx context.Context, rec *storedRelease, index int, d Dispatch, jobs []github.WorkflowJob, paused bool) error {
	attempts, err := r.store.WorkItemAttempts(ctx, rec.leaseItem())
	if err != nil {
		return err
	}
	// Copy before mutation so a failed save leaves the last checkpoint intact.
	j := *d.Judgement
	j.Cuts = slices.Clone(j.Cuts)
	d.Judgement = &j
	find := func(generation int64) *controlplane.AttemptRecord {
		i := slices.IndexFunc(attempts, func(a controlplane.AttemptRecord) bool {
			return a.Generation == generation
		})
		if i >= 0 {
			return &attempts[i]
		}
		return nil
	}
	var next int64 = 1
	if len(attempts) != 0 {
		next = attempts[len(attempts)-1].Generation + 1
	}
	for i, job := range jobs {
		if i == len(j.Cuts) {
			j.Cuts = append(j.Cuts, logread.LogCut{CheckID: job.ID})
		}
		cut := &j.Cuts[i]
		if attempt := find(cut.Generation); attempt != nil {
			if attempt.State == measures.StateOpen {
				return nil
			}
			if !cut.Done {
				var log []byte
				if r.prepared.matches(rec.leaseItem(), cut.Generation) {
					log = r.prepared.log
				}
				if err := cut.Finish(ctx, r.client, *attempt, log); err != nil {
					return err
				}
				if err := r.saveDispatch(ctx, rec, index, d, "workflow job log excerpt recorded"); err != nil {
					return err
				}
				return r.settleJudgeAttempt(ctx, *attempt)
			}
			if err := r.settleJudgeAttempt(ctx, *attempt); err != nil {
				return err
			}
		}
		if !cut.Done {
			if paused {
				return nil
			}
			return r.wantLogReader(ctx, rec, index, d, cut, job.Name, max(cut.Generation, next))
		}
	}
	if attempt := find(j.Generation); attempt != nil {
		if attempt.State == measures.StateOpen {
			return nil
		}
		if j.Answer == "" {
			j.Answer, j.Reason = runVerdict(*attempt, max(1, len(jobs)), j.Refusal)
			if err := r.saveDispatch(ctx, rec, index, d, "workflow failure judged "+j.Answer); err != nil {
				return err
			}
		}
		return r.settleJudgeAttempt(ctx, *attempt)
	}
	if paused || j.Answer != "" {
		return nil
	}
	return r.wantRunJudge(ctx, rec, index, d, jobs, max(j.Generation, next))
}

func (r reconciler) settleJudgeAttempt(ctx context.Context, attempt controlplane.AttemptRecord) error {
	if r.prepared.matches(attempt.WorkItem, attempt.Generation) {
		*r.prepared = preparedJudgement{}
	}
	if attempt.State == measures.StateEnded {
		// An ended attempt is acknowledged only after its effect is saved.
		_, err := r.store.SettleApplied(ctx, attempt.ID)
		return err
	}
	return nil
}

func (r reconciler) wantLogReader(ctx context.Context, rec *storedRelease, index int, d Dispatch, cut *logread.LogCut, name string, generation int64) error {
	if r.prepared.matches(rec.leaseItem(), generation) {
		return r.repostPreparedJudgement()
	}
	log, err := logread.Download(ctx, r.client, cut.CheckID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		cut.UseFallback()
		cut.Generation = 0 // No reader was granted for this excerpt.
		return r.saveDispatch(ctx, rec, index, d, "workflow job log unavailable")
	}
	job, ok := logread.Job(r.budget, rec.leaseItem(), []int{int(rec.Issue.ObjectID)}, d.head(), generation, name, log)
	if !ok {
		return nil
	}
	previousGeneration, previousDigest := cut.Generation, cut.LogDigest
	cut.Prepare(generation, log)
	if cut.Generation != previousGeneration || cut.LogDigest != previousDigest {
		if err := r.saveDispatch(ctx, rec, index, d, "workflow log reader intent recorded"); err != nil {
			return err
		}
	}
	job.Owner = controlplane.Release
	*r.prepared = preparedJudgement{job: job, log: log}
	// A replay posts demand for the recorded generation. Admission rejects it
	// if that generation already has an attempt.
	return r.leases.Want(job)
}

func (r reconciler) wantRunJudge(ctx context.Context, rec *storedRelease, index int, d Dispatch, jobs []github.WorkflowJob, generation int64) error {
	if r.prepared.matches(rec.leaseItem(), generation) {
		return r.repostPreparedJudgement()
	}
	profile, ok := r.budget.Choose(judge.Role, 0, nil, "")
	if !ok {
		return nil
	}
	brief, files := r.runJudgeBrief(ctx, rec, index, d, jobs)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if d.Judgement.Generation != generation {
		d.Judgement.Generation = generation
		if err := r.saveDispatch(ctx, rec, index, d, "workflow judge intent recorded"); err != nil {
			return err
		}
	}
	job := controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:  rec.leaseItem(),
			Role:      judge.Role,
			Charged:   []int{int(rec.Issue.ObjectID)},
			StartHead: d.head(),
			Profile:   profile.String(),
			Rates:     r.budget.Rates(profile),
		},
		Owner:         controlplane.Release,
		Generation:    generation,
		Slots:         map[string]int{"agent": 1},
		Brief:         brief,
		Files:         files,
		TrimFileTails: true,
		ResultContext: &controlplane.ResultContext{Refusal: d.Judgement.Refusal},
	}
	*r.prepared = preparedJudgement{job: job}
	return r.leases.Want(job)
}

func (r reconciler) repostPreparedJudgement() error {
	// Evidence belongs to the generation, while pacing can change until grant.
	job := r.prepared.job
	profile, ok := r.budget.Choose(job.Role, 0, nil, "")
	if !ok {
		r.leases.WithdrawRelease(job.WorkItem)
		return nil
	}
	job.Profile, job.Rates = profile.String(), r.budget.Rates(profile)
	return r.leases.Want(job)
}

func runVerdict(attempt controlplane.AttemptRecord, surprises int, refusal bool) (string, string) {
	result, valid := judge.Decode(attempt, roles.Context{Refusal: refusal})
	if !valid || !result.Covers(surprises) || result.Cause != nil {
		return "real", judge.InvalidVerdict
	}
	rank := []string{"flake", "environment", "spent", "real"}
	answer := 0
	var reasons []string
	for i, judgement := range result.Judgements {
		if len(judgement.Calls) != 0 || strings.TrimSpace(judgement.Reason) == "" {
			return "real", judge.InvalidVerdict
		}
		answer = max(answer, slices.Index(rank, judgement.Answer))
		reason := judgement.Reason
		if surprises > 1 {
			reason = fmt.Sprintf("Surprise %d (%s): %s", i+1, judgement.Answer, reason)
		}
		reasons = append(reasons, reason)
	}
	return rank[answer], strings.Join(reasons, "\n")
}
