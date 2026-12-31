// Package plan asks a planner for an issue's initial or replacement plan.
// Whether an issue is planned, and what follows a plan, a stop or a claim that
// the issue is already met, are not its decisions.
package plan

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Job is the planner. The attempt and plan are stored together so publication
// can retry from the saved record.
type Job struct {
	cfg  func() *config.Config
	base func() string
	met  metChecker
	git  head
	text issueText
	docs documents
}

// head is the Git that the planner reads.
type head interface {
	Head(ctx context.Context, work string) (string, error)
}

type metChecker interface {
	Check(ctx context.Context, work string, claim author.MetClaim, rec *ledger.Attempt) error
}

type issueText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
}

// documents holds the plan and review that a replacement plan starts from.
type documents interface {
	Load(n int) (issue.Document, error)
}

// New returns the planner. base names the default branch.
func New(cfg func() *config.Config, base func() string, met metChecker, git head, text issueText, docs documents) *Job {
	return &Job{cfg: cfg, base: base, met: met, git: git, text: text, docs: docs}
}

// Run plans o's issue.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	profile := jobs.Escalate(o.Ledger, config.RolePlanner, j.cfg().Roles[config.RolePlanner].Profiles, 0)
	started := time.Now()
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	base, err := j.git.Head(ctx, work.Dir())
	if err != nil {
		return nil, err
	}
	brief, err := j.brief(ctx, o)
	if err != nil {
		return nil, err
	}
	rec := ledger.Attempt{Role: config.RolePlanner, Profile: profile, EnvID: work.EnvID(), Started: started}
	ceilingRemainder := o.Ledger.CeilingRemainder() != nil
	if ceilingRemainder {
		rec.Purpose = ledger.PurposeCeilingRemainder
	}

	var answer Result
	var planText string
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		answer = Result{}
		switch err := json.Unmarshal(run.Result, &answer); {
		case err != nil:
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "result does not match the schema: "+err.Error()
		case answer.Status == ledger.OutcomeStopped:
			problems := answers.ValidateNeed(rec.Role, answer.Need)
			if err := answer.Validate(false); err != nil {
				problems = append(problems, answers.Problems(err)...)
			}
			if len(problems) == 0 {
				rec.Stop(answer.Need)
			}
			return problems, nil
		case answer.Status == ledger.OutcomeMet:
			if err := answer.Validate(false); err != nil {
				return answers.Problems(err), nil
			}
			return nil, j.met.Check(ctx, work.Dir(), answer.Met, &rec)
		case answer.Status != "plan" || strings.TrimSpace(answer.Plan) == "":
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "returned no plan"
		case ceilingRemainder && !issues.SameOutcome(answer.ExcludedOutcome, o.Replan.Triage.MovedOutcome):
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "The replacement plan must exclude the recorded moved outcome."
		default:
			text, problems := planWithOwners(answer)
			if len(problems) > 0 {
				return problems, nil
			}
			planText = text
			rec.Outcome = ledger.OutcomeDone
		}
		return nil, nil
	}
	repairing := false
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		turn := jobs.Turn{Text: brief}
		reply, err := slot.Ask(ctx, work, &rec, turn)
		if err != nil {
			return err
		}
		problems, err := read(reply)
		if err != nil {
			return err
		}
		repairing = true
		what := "result"
		if answer.Status == "plan" {
			what = "plan"
		}
		return jobs.AskRepair(ctx, slot, work, &rec, turn, what, reply, problems, read)
	})
	if err != nil {
		if repairing {
			return jobs.FailedRepair(ctx, rec, err)
		}
		return nil, err
	}
	if rec.Outcome != ledger.OutcomeDone {
		return issue.Completed{rec}, nil
	}
	plan := issue.Plan{Started: rec.Started, Profile: rec.Profile, Text: planText, Base: base, Owners: &answer.DecisionOwners, ExcludedOutcome: answer.ExcludedOutcome}
	if ceilingRemainder {
		// Preserve the recorded quote for the scope check in remainderAction.
		plan.ExcludedOutcome = o.Replan.Triage.MovedOutcome
	}
	return planned{rec: rec, plan: plan}, nil
}

// planned stores a plan with the attempt that wrote it.
type planned struct {
	rec  ledger.Attempt
	plan issue.Plan
}

func (r planned) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	issue.AddRecord(&d.Plans, r.plan, n, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(r.plan.Started)), render(r.plan))
	return nil
}
