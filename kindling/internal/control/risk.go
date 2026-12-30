package control

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

type riskVerdict struct {
	Verdict  string `json:"verdict"`
	Category string `json:"category"`
	Path     string `json:"path"`
	Reason   string `json:"reason"`
}

func (s *Kindling) writeRisk(b *strings.Builder, o issue.Snapshot) {
	if !o.Risk.Risky() {
		return
	}
	b.WriteString("\n## Risk\n\nThis change is marked as hard to undo.\n")
	for _, path := range o.Risk.Paths {
		fmt.Fprintf(b, "- Changed risk path %q\n", path)
	}
	if o.Risk.Label {
		fmt.Fprintf(b, "- The issue or pull request carries the %q label\n", s.config().Risk.Label)
	}
	if a := o.Risk.Judged; a != nil && a.Outcome == issue.OutcomeRisky {
		fmt.Fprintf(b, "- A cheap model judged it risky. Its reason, which is a claim to check: %s\n", issue.Neutralise(issue.OneLine(a.Detail, 600)))
	} else if a != nil {
		b.WriteString("- The risk judge could not run on it\n")
	}
	if o.Returnable() {
		b.WriteString(`
Decide first whether the mark is right, before you review. The change is low risk
when no plausible mistake in it could leak a credential, let a change merge
without its review, widen what a role or the sandbox may do, run an unintended
command, lose work, or break a running installation in a way that reverting the
commit does not undo. If it is low risk, set ` + "`low_risk`" + ` to one sentence that says
why, return an empty findings list and a null open decision, and stop: the ordinary reviewer then
reviews it in full. Otherwise, or when you are unsure, set ` + "`low_risk`" + ` to null and
review the change.
`)
	}
}

const lowRiskField = "low_risk"

// withLowRisk adds the hand-back field to the reviewer template's schema. It is
// kindling's own field, so splitLowRisk removes it before the template
// validates the result.
func withLowRisk(schema json.RawMessage) (json.RawMessage, error) {
	extended, err := answers.AddRequiredProperty(schema, lowRiskField, json.RawMessage(`{"type":["string","null"],"description":"Why the change is low risk, to hand it to the ordinary reviewer without reviewing it; otherwise null."}`))
	if err != nil {
		return nil, fmt.Errorf("reviewer schema: %w", err)
	}
	return extended, nil
}

// splitLowRisk takes the hand-back reason out of a result and returns the rest
// for the template. An absent field reads as null.
func splitLowRisk(raw json.RawMessage) (rest json.RawMessage, reason string, problems []string) {
	var reasonText *string
	rest, problems = answers.SplitProperty(raw, lowRiskField, &reasonText)
	return rest, strings.TrimSpace(answers.Deref(reasonText)), problems
}

// riskJob asks a cheap model which reviewer the head's change needs. The
// ledger entry is the only record of the verdict, so a repeat after a crash
// costs at most one more judgment.
type riskJob struct {
	cfg  func() *config.Config
	base func() string
	git  interface {
		Diff(ctx context.Context, dir, base string) (string, error)
	}
	text interface {
		issueText(ctx context.Context, o issue.Snapshot) (string, error)
	}
}

func (j *riskJob) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	profile := jobs.Escalate(o.Ledger, config.RoleRiskJudge, j.cfg().Roles[config.RoleRiskJudge].Profiles, 0)
	rec := issue.Attempt{Role: config.RoleRiskJudge, Profile: profile, Head: head, Started: time.Now(), PlanStarted: o.PlanScope()}
	work, err := c.Open(ctx, head)
	if err != nil {
		return nil, err
	}
	diff, err := j.git.Diff(ctx, work.Dir(), j.base())
	if err != nil {
		return nil, err
	}
	text, err := j.text.issueText(ctx, o)
	if err != nil {
		return nil, err
	}
	brief := text + fmt.Sprintf("\n# Task\n\nJudge the change pull request #%d makes for this issue. It is in /launch/diff.patch, and /work holds its head, read-only.\n", o.PR.Number)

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
		var result riskVerdict
		err := json.Unmarshal(reply.Result, &result)
		switch {
		case err != nil:
			rec.Outcome, rec.Detail = issue.OutcomeFailed, "result does not match the schema: "+err.Error()
		case result.Verdict == issue.OutcomeOrdinary:
			rec.Outcome, rec.Detail = issue.OutcomeOrdinary, result.Reason
		case result.Verdict == issue.OutcomeRisky:
			rec.Outcome, rec.Detail = issue.OutcomeRisky, fmt.Sprintf("%s in %s: %s", result.Category, result.Path, result.Reason)
		default:
			rec.Outcome, rec.Detail = issue.OutcomeFailed, fmt.Sprintf("unknown verdict %q", result.Verdict)
		}
	}
	return issue.Completed{rec}, nil
}
