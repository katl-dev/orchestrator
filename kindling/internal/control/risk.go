package control

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

const (
	outcomeRisky    = "risky"    // risk judge: the change needs the risky-change reviewer
	outcomeOrdinary = "ordinary" // risk judge: the ordinary reviewer is enough
	outcomeLowRisk  = "low_risk" // risky-change reviewer: handed the change to the ordinary reviewer unreviewed
)

// riskMarks is what makes the head risky. The paths and the label are the
// maintainer's and nothing clears them.
type riskMarks struct {
	paths []string
	label bool
	// judged is the attempt behind the judge's mark: its risky verdict, or its
	// last failure when it could not judge the change.
	judged *Attempt
	// unjudged is set when the judge has yet to see the head's change and
	// nothing else marks it.
	unjudged bool
}

func (r riskMarks) risky() bool {
	return len(r.paths) > 0 || r.label || r.judged != nil
}

// returnable reports whether the risky-change reviewer may hand the change to
// the ordinary reviewer: only the judge marked it, and no risky-change review
// of it exists to be dropped by doing so.
func (o observed) returnable() bool {
	return o.risk.judged != nil && len(o.risk.paths) == 0 && !o.risk.label && o.review == nil
}

func (o observed) reviewRole() string {
	if o.designReview() {
		return config.RoleDesignReviewer
	}
	if o.risk.risky() {
		return config.RoleRiskyReviewer
	}
	return config.RoleReviewer
}

// judgedRisk reads the judge's standing verdict on head in one plan's scope. A
// risky verdict survives later changes to the diff until the risky-change
// reviewer returns the change as low risk. That return and an ordinary verdict
// hold only while the change is kept, so a new change is unjudged. A judge that
// keeps failing on a change leaves it marked, because a missed mark costs more
// than a needless one.
//
// The scope is the plan's and not the current allowance's, so that a release
// does not drop a mark while the reviews it selected are still in force.
func (l Ledger) judgedRisk(head string, scope time.Time) (mark *Attempt, unjudged bool) {
	unjudged = true
	failures := 0
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if !a.PlanStarted.Equal(scope) {
			continue
		}
		switch {
		case a.Role == config.RoleRiskJudge && a.Outcome == outcomeRisky:
			mark, unjudged, failures = a, false, 0
		case a.Role == config.RoleRiskJudge && a.Outcome == outcomeOrdinary,
			a.Role == config.RoleRiskyReviewer && a.Outcome == outcomeLowRisk:
			mark, unjudged, failures = nil, !l.keptChange(head, a.Head), 0
		case a.Role == config.RoleRiskJudge && harnessFailure(a.Outcome) && a.class().active(kindJudge) && l.keptChange(head, a.Head):
			if failures++; unjudged && failures >= maxHarnessFailures {
				mark, unjudged = a, false
			}
		}
	}
	return mark, unjudged
}

type riskVerdict struct {
	Verdict  string `json:"verdict"`
	Category string `json:"category"`
	Path     string `json:"path"`
	Reason   string `json:"reason"`
}

func (s *Kindling) writeRisk(b *strings.Builder, o observed) {
	if !o.risk.risky() {
		return
	}
	b.WriteString("\n## Risk\n\nThis change is marked as hard to undo.\n")
	for _, path := range o.risk.paths {
		fmt.Fprintf(b, "- Changed risk path %q\n", path)
	}
	if o.risk.label {
		fmt.Fprintf(b, "- The issue or pull request carries the %q label\n", s.config().Risk.Label)
	}
	if a := o.risk.judged; a != nil && a.Outcome == outcomeRisky {
		fmt.Fprintf(b, "- A cheap model judged it risky. Its reason, which is a claim to check: %s\n", neutralise(oneLine(a.Detail, 600)))
	} else if a != nil {
		b.WriteString("- The risk judge could not run on it\n")
	}
	if o.returnable() {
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
	extended, err := addRequiredProperty(schema, lowRiskField, json.RawMessage(`{"type":["string","null"],"description":"Why the change is low risk, to hand it to the ordinary reviewer without reviewing it; otherwise null."}`))
	if err != nil {
		return nil, fmt.Errorf("reviewer schema: %w", err)
	}
	return extended, nil
}

// splitLowRisk takes the hand-back reason out of a result and returns the rest
// for the template. An absent field reads as null.
func splitLowRisk(raw json.RawMessage) (rest json.RawMessage, reason string, problems []string) {
	var reasonText *string
	rest, problems = splitProperty(raw, lowRiskField, &reasonText)
	return rest, strings.TrimSpace(deref(reasonText)), problems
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
		issueText(ctx context.Context, o observed) (string, error)
	}
}

func (j *riskJob) run(ctx context.Context, c jobContext, o observed) (jobUpdate, error) {
	head := o.pr.Head.SHA
	profile := escalate(o.ledger, config.RoleRiskJudge, j.cfg().Roles[config.RoleRiskJudge].Profiles, 0)
	rec := Attempt{Role: config.RoleRiskJudge, Profile: profile, Head: head, Started: time.Now(), PlanStarted: o.planScope()}
	work, err := c.open(ctx, head)
	if err != nil {
		return nil, err
	}
	diff, err := j.git.Diff(ctx, work.dir(), j.base())
	if err != nil {
		return nil, err
	}
	text, err := j.text.issueText(ctx, o)
	if err != nil {
		return nil, err
	}
	brief := text + fmt.Sprintf("\n# Task\n\nJudge the change pull request #%d makes for this issue. It is in /launch/diff.patch, and /work holds its head, read-only.\n", o.pr.Number)

	var reply jobReply
	err = c.withSlot(ctx, func(slot jobSlot) (err error) {
		reply, err = slot.ask(ctx, work, &rec, jobTurn{text: brief, files: map[string]string{"diff.patch": diff}})
		return err
	})
	if err != nil {
		return nil, err
	}

	rec.Outcome, rec.Detail = reply.outcome, reply.detail
	if reply.outcome == "" {
		var result riskVerdict
		err := json.Unmarshal(reply.result, &result)
		switch {
		case err != nil:
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		case result.Verdict == outcomeOrdinary:
			rec.Outcome, rec.Detail = outcomeOrdinary, result.Reason
		case result.Verdict == outcomeRisky:
			rec.Outcome, rec.Detail = outcomeRisky, fmt.Sprintf("%s in %s: %s", result.Category, result.Path, result.Reason)
		default:
			rec.Outcome, rec.Detail = outcomeFailed, fmt.Sprintf("unknown verdict %q", result.Verdict)
		}
	}
	return completed{rec}, nil
}
