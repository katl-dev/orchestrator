// Package epicsplit has the designer group the children of a full epic, for
// the request that filing staged. Detecting that an epic is full, staging the
// request and moving the children are not its decisions.
//
// It imports no other job, nothing of the loop and never control.
package epicsplit

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// Job is the split designer.
type Job struct {
	cfg  func() *config.Config
	base func() string
}

// New returns the split designer. base names the default branch.
func New(cfg func() *config.Config, base func() string) *Job {
	return &Job{cfg: cfg, base: base}
}

// Run groups the children for the request pending on o, if one still waits.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	p := o.EpicSplit
	if p == nil || p.Groups != nil || p.Failure != "" {
		return nil, nil
	}
	template, err := roles.Load("designer-split")
	if err != nil {
		return nil, err
	}
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	cfg := j.cfg()
	role := config.RoleDesigner
	rec := ledger.Attempt{Role: role, Profile: jobs.Escalate(o.Ledger, role, cfg.Roles[role].Profiles, 0), Started: time.Now(), EnvID: work.EnvID(), Purpose: ledger.PurposeEpicSplit}
	var groups []issues.SplitGroup
	var plan issues.SplitPlan
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		if err := template.Validate(run.Result, roles.Context{DraftCap: p.Snapshot.BatchCap}); err != nil {
			return answers.Problems(err), nil
		}
		var result struct {
			Status string
			Groups []issues.SplitGroup
			Need   *answers.Need
		}
		if err := json.Unmarshal(run.Result, &result); err != nil {
			return []string{err.Error()}, nil
		}
		if result.Status == "stopped" {
			rec.Stop(answers.TranslateNeed(*result.Need))
			return nil, nil
		}
		checked, err := issues.ValidateEpicSplit(p.Snapshot, result.Groups)
		if err != nil {
			return []string{err.Error()}, nil
		}
		groups, plan = result.Groups, checked
		rec.Outcome, rec.Detail = ledger.OutcomeDone, fmt.Sprintf("Group %d children into %d epics under #%d.", len(plan.Moves), len(groups), p.Epic)
		return nil, nil
	}
	turn := jobs.Turn{
		Text:         p.Brief,
		Schema:       template.Schema(),
		Instructions: &jobs.Instructions{Text: template.CommonBody + "\n\n" + template.Body, Web: template.Web},
		Timeout:      boundedTurn(template.Limits.TurnRuntime, cfg.Limits.AttemptTimeout.Duration),
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, work, &rec, turn, read)
	})
	if err != nil {
		if jobs.Stopping(ctx, err) {
			return nil, err
		}
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
	}
	rec.Detail = ledger.OneLine(rec.Detail, 800)
	return groupedEpic{request: *p, rec: rec, groups: groups, plan: plan}, nil
}

// boundedTurn is the timeout of a turn whose own limit is below the attempt's,
// and zero for the attempt's.
//
// Deliberate duplication: control/jobs/requirement's boundedTurn bounds the
// judge's turn the same way. Join them in a shared package once more jobs bound
// a turn.
func boundedTurn(limit, attempt time.Duration) time.Duration {
	if limit > 0 && (attempt <= 0 || limit < attempt) {
		return limit
	}
	return 0
}
