// Package requirement asks a judge to settle a stop that is a conflict between
// requirements. Which stops are judged, when the grant is due and applying the
// judgment are not its decisions.
//
// It imports no other job, nothing of the loop and never control.
package requirement

import (
	"context"
	"errors"
	"fmt"
	"time"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

var errRequirementCompactions = errors.New("requirement judge exceeded the compaction limit")

// Job is the Requirement judge. A stop is granted one judgment, so a launched
// one is recorded however it ends.
type Job struct {
	cfg    func() *config.Config
	base   func() string
	judges judges.Chooser
	git    tree
	live   observer
	facts  facts
}

// tree is the Git that the judge's brief reads.
type tree interface {
	Head(ctx context.Context, work string) (string, error)
	RevisionDiff(ctx context.Context, dir, base, head string) (string, error)
}

// observer reads the issue as it is now, after what the pass observed.
type observer interface {
	Observe(ctx context.Context, number int, branch string) (github.Observation, error)
}

// facts is what the judge is told of the issue and whether it is still admitted.
type facts interface {
	Selects(ghIssue github.Issue) bool
	RequirementComments(ctx context.Context, n int) ([]github.Comment, error)
	WriteIssueText(b *brief.Brief, ghIssue github.Issue, comments []github.Comment)
	WriteStopEvidence(b *brief.Brief, o issue.Snapshot)
}

// New returns the Requirement judge. base names the default branch.
func New(cfg func() *config.Config, base func() string, chooser judges.Chooser, git tree, live observer, told facts) *Job {
	return &Job{cfg: cfg, base: base, judges: chooser, git: git, live: live, facts: told}
}

// Run judges the requirement stop that ends o's ledger.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	stop := o.Ledger.Last()
	rec := ledger.Attempt{
		Role:        config.RoleRequirementJudge,
		Started:     time.Now(),
		Requirement: &ledger.RequirementJudgment{Stop: stop.Started},
	}
	if launched, err := j.ask(ctx, c, o, stop, &rec); err != nil {
		// A drain can keep the completed reply and resume its repair. A
		// hard stop spends the grant once the judge has been launched.
		if jobs.Draining(ctx) || jobs.Stopping(ctx, err) && !launched {
			return nil, err
		}
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
	}
	return issue.Completed{rec}, nil
}

// ask takes the judgment into rec and reports whether the judge was launched.
func (j *Job) ask(ctx context.Context, c jobs.Context, o issue.Snapshot, stop, rec *ledger.Attempt) (launched bool, err error) {
	n := o.Issue.Number
	cfg := j.cfg()
	rec.Profile, err = shared.SelectIndependent(cfg.Roles[rec.Role].Profiles, &stop.Profile, "", j.judges.Family)
	if err != nil {
		return false, err
	}
	template := cfg.Templates[rec.Role]
	if template == nil {
		return false, fmt.Errorf("the Requirement judge template is unavailable")
	}
	// Read a separate default-branch tree. Delivery's checked and kept
	// work stays available to the author, and only the PR diff reaches /launch.
	work, err := c.Checkout(ctx, j.base(), true)
	if err != nil {
		return false, err
	}
	report, err := work.Shell(ctx, false)
	if err == nil && report != "" {
		err = fmt.Errorf("judge development shell: %s", report)
	}
	if err != nil {
		return false, err
	}
	rec.EnvID = work.EnvID()
	judgment := rec.Requirement
	judgment.Base, err = j.git.Head(ctx, work.Dir())
	if err != nil {
		return false, err
	}
	comments, err := j.facts.RequirementComments(ctx, n)
	if err != nil {
		return false, err
	}
	judgment.Inputs = issue.RequirementInputsOf(o.Issue, o.PR, comments)
	live, err := j.live.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return false, err
	}
	live.PR = o.Ledger.WithoutCompletedPR(live.Issue, live.PR)
	if issue.Held(live.Issue, live.PR) {
		return false, fmt.Errorf("a maintainer hold arrived before the Requirement judge ran")
	}
	if live.Issue.State != "open" || live.PR != nil && live.PR.Merged || !j.facts.Selects(live.Issue) ||
		judgment.Inputs != issue.RequirementInputsOf(live.Issue, live.PR, comments) {
		return false, fmt.Errorf("the admitted issue or pull request changed before judgment")
	}
	var patch string
	if judgment.Inputs.PR != 0 {
		if patch, err = j.git.RevisionDiff(ctx, work.Dir(), judgment.Base, judgment.Inputs.Head); err != nil {
			return false, err
		}
	}
	text, files := j.brief(o, comments, stop, *judgment, patch)
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		answer, problems := decodeAnswer(template, run.Result)
		if len(problems) == 0 {
			judgment.Answer = answer
			rec.Outcome, rec.Detail = ledger.OutcomeDone, answer.Action+": "+answer.Reason
		}
		return problems, nil
	}
	// The judge is asked once, so that an interrupted judgment spends the grant.
	turn := jobs.Turn{
		Text:        text,
		Files:       files,
		Once:        true,
		Timeout:     boundedTurn(template.Limits.TurnRuntime, cfg.Limits.AttemptTimeout.Duration),
		Compactions: &jobs.CompactionLimit{Max: template.Limits.Compactions, Exceeded: errRequirementCompactions},
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		reply, err := slot.Ask(ctx, work, rec, turn)
		launched = reply.Launched
		if err != nil {
			return err
		}
		problems, err := read(reply)
		if err != nil {
			return err
		}
		return jobs.AskRepair(ctx, slot, work, rec, turn, "review", reply, problems, read)
	})
	return launched, err
}

// boundedTurn is the timeout of a turn whose own limit is below the attempt's,
// and zero for the attempt's.
//
// Deliberate duplication: control/jobs/epicsplit's boundedTurn bounds the split
// designer's turn the same way. Join them in a shared package once more jobs bound a turn.
func boundedTurn(limit, attempt time.Duration) time.Duration {
	if limit > 0 && (attempt <= 0 || limit < attempt) {
		return limit
	}
	return 0
}
