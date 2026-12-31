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
	scope  scopeInputs
	halt   func() error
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

// scopeInputs reads the evidence for a reviewed delivery and verifies the
// live issue and PR before it is admitted to the model.
type scopeInputs interface {
	ScopeEvidence(context.Context, issue.Snapshot) (*ledger.ScopeEvidence, error)
	CheckDiagnosisSource(context.Context, int, ledger.ScopeSource) error
	RevisionDiff(context.Context, string, string, string) (string, error)
}

// builds identifies the running kindling.
type builds interface {
	// SyncBuild returns the commit the running kindling was built from, or ""
	// when its build cannot be identified.
	SyncBuild(ctx context.Context) (string, error)
}

// New returns the diagnoser. base names the default branch and family the model
// family of a profile.
func New(cfg func() *config.Config, base func() string, family func(string) string, dirs issueDirs, running builds, told facts, scope scopeInputs, halt func() error) *Job {
	return &Job{cfg: cfg, base: base, family: family, dirs: dirs, builds: running, facts: told, scope: scope, halt: halt}
}

// Order is the stop the loop would otherwise raise.
type Order struct {
	Stop      ledger.Statement
	Diagnosis *ledger.CeilingDiagnosis // the interrupted step and any early evidence
	AtCeiling bool                     // the allowance under which the answer is requested
}

// With is the diagnosis of o's stop.
func (j *Job) With(o Order) jobs.Job { return ordered{j, o} }

type ordered struct {
	*Job
	Order
}

func (j ordered) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	rec := ledger.Attempt{Role: config.RoleDiagnoser, Started: time.Now(), Statement: &j.Stop}
	var scope *ledger.ScopeEvidence
	saved := savedDiagnosis(c, o.Suspended)
	if saved != nil {
		// The charge may have moved the issue to the ceiling. Keep the
		// action list the original grant asked the diagnoser to answer.
		rec = *saved
		if d := rec.CeilingDiagnosis; d != nil {
			copy := *d
			rec.CeilingDiagnosis = &copy
			scope = d.Scope
		}
	} else if d := j.Diagnosis; d != nil {
		copy := *d
		scope = d.Scope
		if scope == nil && j.scope != nil {
			var err error
			scope, err = j.scope.ScopeEvidence(ctx, o)
			if err != nil {
				return nil, err
			}
		}
		if scope != nil && scope.Source.Reviewed {
			copy.Scope = scope
		}
		if j.AtCeiling || copy.Scope != nil {
			rec.CeilingDiagnosis = &copy
		}
		if j.AtCeiling {
			rec.Purpose = ledger.PurposeCeilingDiagnosis
		}
	}
	atCeiling := rec.Purpose == ledger.PurposeCeilingDiagnosis
	// The attempt that stopped may have met a broken harness, so prefer the other.
	var stopped *string
	for _, a := range o.Ledger.Attempts {
		if a.Profile != "" {
			stopped = &a.Profile
		}
	}
	if rec.Profile == "" {
		profile, err := shared.SelectIndependent(j.cfg().Roles[config.RoleDiagnoser].Profiles, stopped, "", j.family)
		if err != nil {
			if rec.CeilingDiagnosis == nil {
				return nil, err
			}
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
			return issue.Completed{rec}, nil
		}
		rec.Profile = profile
	}

	t, err := j.decide(ctx, c, o, &rec, scope, atCeiling)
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

func savedDiagnosis(c jobs.Context, saved *issue.SuspendedJob) *ledger.Attempt {
	if saved != nil && c.Resume("", nil) {
		for _, entry := range saved.Attempts {
			if entry.Attempt.Role == config.RoleDiagnoser {
				return &entry.Attempt
			}
		}
	}
	return nil
}

// decide returns the decision, or nil with the outcome recorded on rec when
// the attempt ended without a result.
func (j ordered) decide(ctx context.Context, c jobs.Context, o issue.Snapshot, rec *ledger.Attempt, scope *ledger.ScopeEvidence, atCeiling bool) (*ledger.Triage, error) {
	files, err := j.streams(o.Issue.Number)
	if err != nil {
		return nil, err
	}
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	if scope != nil {
		if err := j.scope.CheckDiagnosisSource(ctx, o.Issue.Number, scope.Source); err != nil {
			return nil, err
		}
		if scope.Base != "" {
			patch, err := j.scope.RevisionDiff(ctx, work.Dir(), scope.Base, scope.Source.Head)
			if err == nil {
				files["diff.patch"] = patch
			} else {
				copy := *scope
				copy.Base = ""
				scope = &copy
				if rec.CeilingDiagnosis != nil {
					rec.CeilingDiagnosis.Scope = scope
				}
			}
		}
		o.LatestReview = o.ScopeReview()
	}
	turn := jobs.Turn{Files: files, Once: rec.CeilingDiagnosis != nil && rec.CeilingDiagnosis.Early}
	b, err := j.brief(ctx, o, *rec.Statement, files, turn.Once)
	if err != nil {
		return nil, err
	}
	if scope != nil {
		scopeBrief(b, o, scope)
	}
	if d := rec.CeilingDiagnosis; d != nil {
		ceilingBrief(b, o, *d, atCeiling)
		if turn.Schema, err = diagnosisSchema(*d, atCeiling); err != nil {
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
	// A completed turn is checkpointed. A new build may adopt its answer
	// under the original grant before applying it.
	if j.halt != nil {
		if err := j.halt(); err != nil {
			return nil, err
		}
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
		if err := readDiagnosis(rec.CeilingDiagnosis, o, &t, reply.Result, atCeiling); err != nil {
			return nil, err
		}
		return &t, nil
	}
	if !slices.Contains([]string{ledger.TriageRetry, ledger.TriageExisting, ledger.TriageTask, ledger.TriageDesign, ledger.TriageMaintainer}, t.Action) {
		return nil, fmt.Errorf("the diagnosis returned the unknown action %q", t.Action)
	}
	return &t, nil
}
