// Package closure has the designer assess a triager's recommendation to close
// an issue. Whether an assessment is due and carrying it out, transfers and all,
// are not its decisions.
//
// It imports no other job, nothing of the loop and never control.
package closure

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Job is the closure designer.
type Job struct {
	cfg   func() *config.Config
	base  func() string
	facts facts
}

// facts is what the designer is told of the issue and of what it may file.
type facts interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
	WriteLinkedWork(ctx context.Context, b *brief.Brief, n int) error
	// Triageable reports whether ordinary triage is still available to the
	// issue, which is when its closure may file new work.
	Triageable(o issue.Snapshot) bool
}

// New returns the closure designer. base names the default branch.
func New(cfg func() *config.Config, base func() string, told facts) *Job {
	return &Job{cfg: cfg, base: base, facts: told}
}

// Run assesses the pending decision to close o's issue.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	n := o.Issue.Number
	decision, _ := o.PendingClosure()
	t, target := decision.Triage, decision.TriageTarget
	if target == nil || issue.ClosureScope(o.Issue) != target.SourceScope {
		return issue.Completed{issue.RefusedDecision(issue.SourceChanged)}, nil
	}
	if strings.TrimSpace(t.Reason) == "" || strings.TrimSpace(t.Evidence) == "" ||
		t.PRDisposition != "" || t.ReplacementBody != "" {
		return issue.Completed{issue.RefusedDecision("Closing an issue requires a reason and evidence without a replacement body or PR disposition.")}, nil
	}
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	text, err := j.facts.IssueText(ctx, o)
	if err != nil {
		return nil, err
	}
	b := brief.New(text)
	if err := j.facts.WriteLinkedWork(ctx, b, n); err != nil {
		return nil, err
	}
	b.Task("Assess the proposed closure in closure mode. /work holds the default branch, read-only.")
	b.Section("Triage finding")
	b.Text("%s\n\n%s", t.Reason, t.Evidence)
	if target.PR > 0 {
		b.Text("Triage saw the issue's open PR #%d at %s.", target.PR, target.Head)
	}

	cfg := j.cfg()
	role := config.RoleDesigner
	rec := ledger.Attempt{
		Role:       role,
		Profile:    jobs.Escalate(o.Ledger, role, cfg.Roles[role].Profiles, 0),
		Started:    time.Now(),
		EnvID:      work.EnvID(),
		ClosureFor: decision.Started,
	}
	atCeiling := decision.Purpose == ledger.PurposeCeilingTriage || o.Spend.Outcome == issues.AtCeiling
	allowFiling := j.facts.Triageable(o)
	if decision.Purpose == ledger.PurposeCeilingTriage {
		allowFiling = target.AllowFiling
	}
	if atCeiling {
		rec.Purpose = ledger.PurposeCeilingClosure
		rec.TriageTarget = &ledger.TriageTarget{AllowFiling: allowFiling}
		if !allowFiling {
			b.Task("The filing allowance is exhausted. Return no new drafts.")
		}
	}
	var result issue.ClosureResult
	prompt, _ := b.Turn()
	// read takes the run's result into rec and returns what makes it unusable.
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		result = issue.ClosureResult{}
		if err := json.Unmarshal(run.Result, &result); err != nil {
			return []string{"The closure assessment could not be read."}, nil
		}
		if atCeiling && !allowFiling && len(result.Drafts) > 0 {
			return []string{"The ceiling closure cannot file drafts at the filing bound."}, nil
		}
		if problem := answers.ValidateClosure(result, o.Issue); problem != "" {
			return []string{problem}, nil
		}
		rec.Outcome, rec.Detail = result.Verdict, result.Reason
		return nil, nil
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, work, &rec, jobs.Turn{Text: prompt, Schema: schema}, read)
	})
	rec.Detail = ledger.OneLine(rec.Detail, 800)
	if err != nil {
		return jobs.FailedRepair(ctx, rec, err)
	}
	if ledger.HarnessFailure(rec.Outcome) {
		return issue.Completed{rec}, nil
	}
	return closureAssessed{rec: rec, result: result}, nil
}

// closureAssessed stores an answer and its account together, so that the
// account is published by its key before the answer is acted on. A decision
// has one account: a second answer keeps only its attempt.
type closureAssessed struct {
	rec    ledger.Attempt
	result issue.ClosureResult
}

func (r closureAssessed) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	key := issue.KeyMarker(issue.KindClosure, ledger.TimeKey(r.rec.ClosureFor))
	body := "**Closure assessment.**\n\n" + issue.Neutralise(r.rec.Detail)
	k := slices.IndexFunc(d.ClosureAssessments, func(rec issue.DisplayRecord[issue.ClosureResult]) bool { return rec.Display.Marker == key })
	switch {
	case k < 0:
		issue.AddRecord(&d.ClosureAssessments, r.result, n, key, body)
	case d.ClosureAssessments[k].Value.Verdict == "":
		// Ledgers hold accounts that a failed run wrote, which are no answer.
		d.ClosureAssessments[k].Value = r.result
		d.ClosureAssessments[k].Display.Body, d.ClosureAssessments[k].Display.Pending = body, true
	}
	return nil
}
