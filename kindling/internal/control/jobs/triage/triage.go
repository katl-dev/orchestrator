// Package triage asks a triager whether a stopped issue still holds and what
// unblocks it. When an issue is triaged, on what terms, and carrying out or
// refusing the decision are not its decisions.
//
// It imports no other job, nothing of the loop and never control.
package triage

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Job is the triager. It records its decision and what the decision was made
// on in one attempt.
type Job struct {
	cfg         func() *config.Config
	base        func() string
	text        issueText
	docs        documents
	replacement replacementEvidence
}

type issueText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
	WriteLinkedWork(ctx context.Context, b *brief.Brief, n int) error
	WriteStop(b *brief.Brief, o issue.Snapshot)
	WriteOpenIssues(ctx context.Context, b *brief.Brief, except int) error
	RecordedIssue(ctx context.Context, n int) (github.Issue, error)
}

// documents holds the earlier plans that a restricted triage is shown.
type documents interface {
	Load(n int) (issue.Document, error)
}

// New returns the triager. base names the default branch.
func New(cfg func() *config.Config, base func() string, text issueText, docs documents) *Job {
	return &Job{cfg: cfg, base: base, text: text, docs: docs}
}

// Order is what the loop decided about the triage it wants.
type Order struct {
	Reason            string // why the issue stopped
	Final             bool   // the ordinary allowance is spent
	Restricted        bool   // one decision for a diagnosed scope
	AllowFiling       bool
	DivisionAllowance issues.DivisionAllowance
	Direct            bool
	ScopeDiagnosis    *ledger.CeilingDiagnosis
	FollowClosure     bool // the issue was just found to stand, so it may not be closed
}

// With is the triage run on o's terms.
func (j *Job) With(o Order) jobs.Job { return ordered{j, o} }

type ordered struct {
	*Job
	Order
}

func (j ordered) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	order := j.Order
	profile := jobs.Escalate(o.Ledger, config.RoleTriager, j.cfg().Roles[config.RoleTriager].Profiles, 0)
	started := time.Now()
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	offer, patch, err := j.reviewedReplacement(ctx, o, work)
	if err != nil {
		return nil, err
	}
	brief, err := j.brief(ctx, o, offer)
	if err != nil {
		return nil, err
	}
	rec := ledger.Attempt{Role: config.RoleTriager, Profile: profile, EnvID: work.EnvID(), Started: started, Final: order.Final}
	if order.Restricted {
		rec.Purpose = ledger.PurposeCeilingTriage
		rec.TriageTarget = &ledger.TriageTarget{SourceScope: issue.ClosureScope(o.Issue), Stop: order.Reason, AllowFiling: order.AllowFiling, SplitForbidden: o.SplitDepth >= issues.MaxSplitDepth, ReviewReplacement: offer}
		if o.PR != nil && o.PR.State == "open" {
			rec.TriageTarget.PR, rec.TriageTarget.Head = o.PR.Number, o.PR.Head.SHA
		}
		if o.ReadablePlan() {
			rec.TriageTarget.PlanStarted = o.Plan.Started
		}
	}
	if order.Final {
		// Keep the reason the triager saw, including any refusal or closure
		// assessment, so a failed final triage can report it after restart.
		rec.TriageTarget = &ledger.TriageTarget{Stop: order.Reason}
	}
	turn := jobs.Turn{Text: brief}
	if order.Restricted {
		actions := `"close_issue", "maintainer"`
		if order.AllowFiling && !rec.TriageTarget.SplitForbidden && o.AuthorRole() == config.RoleImplementer {
			actions += `, "split"`
		}
		schema := Schema
		if offer != nil {
			actions += `, "replace"`
			schema = replacementSchema()
			turn.Files = map[string]string{"diff.patch": patch}
			turn.Once = true
		}
		turn.Schema = json.RawMessage(strings.Replace(string(schema),
			`"retry", "existing", "task", "design", "maintainer", "change", "redo", "split", "close_issue"`, actions, 1))
	}
	var run jobs.Reply
	err = c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		run, err = slot.Ask(ctx, work, &rec, turn)
		return err
	})
	if err != nil {
		if !order.Final && !order.Restricted || jobs.Stopping(ctx, err) {
			return nil, err
		}
		run.Outcome, run.Detail = ledger.OutcomeFailed, err.Error()
	}

	rec.Outcome, rec.Detail = run.Outcome, run.Detail
	if run.Outcome == "" {
		var t ledger.Triage
		resultErr := json.Unmarshal(run.Result, &t)
		if resultErr == nil && t.Action == ledger.TriageReplace {
			resultErr = decodeReplacement(run.Result, &t)
		}
		if resultErr != nil {
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "result does not match the schema: "+resultErr.Error()
		} else {
			rec.Outcome, rec.Detail, rec.Triage = ledger.OutcomeDone, t.Action+": "+t.Reason, &t
			switch {
			case order.Restricted && t.Action == ledger.TriageReplace:
				if _, err := answers.ReviewedReplacement(o, &rec); err != nil {
					rec.Outcome, rec.Detail, rec.Triage = ledger.OutcomeFailed, err.Error(), nil
				}
			case t.Action == ledger.TriageReplace || t.Supplied():
				rec.Outcome, rec.Detail, rec.Triage = ledger.OutcomeFailed, "The replacement account is only available for an offered replace action.", nil
			case order.Restricted:
				if problem := answers.ValidateCeilingChoice(o, &rec); problem != "" {
					rec.Outcome, rec.Detail, rec.Triage = ledger.OutcomeFailed, problem, nil
				} else if t.Action == ledger.TriageSplit {
					replacement := o.Issue
					replacement.Body = issue.ReplacementBody(o.Issue, t.ReplacementBody)
					rec.TriageTarget.ReplacementScope = issue.ClosureScope(replacement)
				}
			case !order.Final && t.Action == ledger.TriageClose && order.FollowClosure:
				rec.Outcome, rec.Detail, rec.Triage = ledger.OutcomeFailed, "closure is unavailable after the designer found that the issue stands", nil
			case !order.Final && (t.Replans() || t.Action == ledger.TriageClose):
				rec.TriageTarget = &ledger.TriageTarget{}
				if t.Action == ledger.TriageClose {
					rec.TriageTarget.SourceScope = issue.ClosureScope(o.Issue)
					rec.TriageTarget.Stop = order.Reason
				}
				if o.ReadablePlan() {
					rec.TriageTarget.PlanStarted = o.Plan.Started
				}
				if o.PR != nil && o.PR.State == "open" {
					rec.TriageTarget.PR, rec.TriageTarget.Head = o.PR.Number, o.PR.Head.SHA
				}
			}
		}
	}
	return issue.Completed{rec}, nil
}
