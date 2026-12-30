// Package diagnose asks why kindling is about to hand an issue over and what
// should follow instead. Which stops are diagnosed, when the diagnosis is
// spent and carrying out or refusing its decision are not its decisions.
//
// It imports no other job, nothing of the loop and never control.
package diagnose

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Job is the diagnoser. Any failure is recorded as a spent diagnosis, so the
// issue is handed over rather than retried by a kindling that may be what is
// broken.
type Job struct {
	cfg    func() *config.Config
	base   func() string
	family func(profile string) string
	dirs   issueDirs
	facts  facts
	builds builds
}

// issueDirs locates the directory that holds an issue's attempt streams.
type issueDirs interface {
	IssueDir(n int) string
}

// facts is what the diagnoser is told of the issue and the running kindling.
type facts interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
	WriteLinkedWork(ctx context.Context, b *brief.Brief, n int) error
	WriteStop(b *brief.Brief, o issue.Snapshot)
	WriteOpenIssues(ctx context.Context, b *brief.Brief, except int) error
}

// builds identifies the running kindling.
type builds interface {
	// SyncBuild returns the commit the running kindling was built from, or ""
	// when its build cannot be identified.
	SyncBuild(ctx context.Context) (string, error)
}

// New returns the diagnoser. base names the default branch and family the model
// family of a profile.
func New(cfg func() *config.Config, base func() string, family func(string) string, dirs issueDirs, running builds, told facts) *Job {
	return &Job{cfg: cfg, base: base, family: family, dirs: dirs, builds: running, facts: told}
}

// Order is the stop the loop would otherwise raise.
type Order struct {
	Stop    ledger.Statement
	Ceiling *ledger.CeilingDiagnosis // set when the stop is the spend ceiling
}

// With is the diagnosis of o's stop.
func (j *Job) With(o Order) jobs.Job { return ordered{j, o} }

type ordered struct {
	*Job
	Order
}

func (j ordered) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	rec := ledger.Attempt{Role: config.RoleDiagnoser, Started: time.Now(), Statement: &j.Stop}
	if j.Ceiling != nil {
		rec.Purpose, rec.CeilingDiagnosis = ledger.PurposeCeilingDiagnosis, j.Ceiling
	}
	// The attempt that stopped may have met a broken harness, so prefer the other.
	var stopped *string
	for _, a := range o.Ledger.Attempts {
		if a.Profile != "" {
			stopped = &a.Profile
		}
	}
	profile, err := shared.SelectIndependent(j.cfg().Roles[config.RoleDiagnoser].Profiles, stopped, "", j.family)
	if err != nil {
		if j.Ceiling == nil {
			return nil, err
		}
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
		return issue.Completed{rec}, nil
	}
	rec.Profile = profile

	t, err := j.decide(ctx, c, o, &rec)
	switch {
	case jobs.Stopping(ctx, err):
		return nil, err
	case err != nil:
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
	case t != nil:
		rec.Outcome, rec.Detail, rec.Triage = ledger.OutcomeDone, t.Action+": "+t.Reason, t
	}
	return issue.Completed{rec}, nil
}

// decide returns the decision, or nil with the outcome recorded on rec when
// the attempt ended without a result.
func (j ordered) decide(ctx context.Context, c jobs.Context, o issue.Snapshot, rec *ledger.Attempt) (*ledger.Triage, error) {
	files, err := j.streams(o.Issue.Number)
	if err != nil {
		return nil, err
	}
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	turn := jobs.Turn{Files: files}
	b, err := j.brief(ctx, o, files)
	if err != nil {
		return nil, err
	}
	if j.Ceiling != nil {
		ceilingBrief(b, o, *j.Ceiling)
		if turn.Schema, err = ceilingSchema(); err != nil {
			return nil, err
		}
	}

	turn.Text, _ = b.Turn()

	var reply jobs.Reply
	err = c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		reply, err = slot.Ask(ctx, work, rec, turn)
		return err
	})
	if err != nil {
		return nil, err
	}
	if reply.Outcome != "" {
		rec.Outcome, rec.Detail = reply.Outcome, reply.Detail
		return nil, nil
	}
	var t ledger.Triage
	if err := json.Unmarshal(reply.Result, &t); err != nil {
		return nil, fmt.Errorf("result does not match the schema: %w", err)
	}
	if rec.CeilingDiagnosis != nil {
		if err := readCeiling(rec.CeilingDiagnosis, o, t, reply.Result); err != nil {
			return nil, err
		}
		return &t, nil
	}
	if !slices.Contains([]string{ledger.TriageRetry, ledger.TriageExisting, ledger.TriageTask, ledger.TriageDesign, ledger.TriageMaintainer}, t.Action) {
		return nil, fmt.Errorf("the diagnosis returned the unknown action %q", t.Action)
	}
	return &t, nil
}
