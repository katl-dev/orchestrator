// Package risk asks a cheap model whether a pull request's head needs the
// risky-change reviewer. Whether a head is judged, what a verdict marks and
// what the reviewer is told of it are not its decisions.
package risk

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Job is the risk judge. The ledger entry is the only record of the verdict,
// so a repeat after a crash costs at most one more judgment.
type Job struct {
	cfg  func() *config.Config
	base func() string
	git  differ
	text issueText
}

// differ is the Git that the judge reads.
type differ interface {
	Diff(ctx context.Context, dir, base string) (string, error)
}

type issueText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
}

// New returns the risk judge. base names the ref a change is compared against.
func New(cfg func() *config.Config, base func() string, git differ, text issueText) *Job {
	return &Job{cfg: cfg, base: base, git: git, text: text}
}

// Run judges the head of o's pull request.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	profile := jobs.Escalate(o.Ledger, config.RoleRiskJudge, j.cfg().Roles[config.RoleRiskJudge].Profiles, 0)
	rec := ledger.Attempt{Role: config.RoleRiskJudge, Profile: profile, Head: head, Started: time.Now(), PlanStarted: o.PlanScope()}
	work, err := c.Open(ctx, head)
	if err != nil {
		return nil, err
	}
	diff, err := j.git.Diff(ctx, work.Dir(), j.base())
	if err != nil {
		return nil, err
	}
	brief, err := j.brief(ctx, o)
	if err != nil {
		return nil, err
	}

	var reply jobs.Reply
	err = c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		reply, err = slot.Ask(ctx, work, &rec, jobs.Turn{Text: brief, Files: map[string]string{"diff.patch": diff}})
		return err
	})
	if err != nil {
		return nil, err
	}

	rec.Outcome, rec.Detail = reply.Outcome, reply.Detail
	if reply.Outcome == "" {
		var result verdict
		err := json.Unmarshal(reply.Result, &result)
		switch {
		case err != nil:
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "result does not match the schema: "+err.Error()
		case result.Verdict == ledger.OutcomeOrdinary:
			rec.Outcome, rec.Detail = ledger.OutcomeOrdinary, result.Reason
		case result.Verdict == ledger.OutcomeRisky:
			rec.Outcome, rec.Detail = ledger.OutcomeRisky, fmt.Sprintf("%s in %s: %s", result.Category, result.Path, result.Reason)
		default:
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, fmt.Sprintf("unknown verdict %q", result.Verdict)
		}
	}
	return issue.Completed{rec}, nil
}
