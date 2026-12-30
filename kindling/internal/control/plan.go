package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// planJob asks for an initial or replacement plan. The attempt and plan
// are stored together so publication can retry from the saved record.
type planJob struct {
	cfg  func() *config.Config
	base func() string
	met  *author.MetChecker
	git  interface {
		Head(ctx context.Context, work string) (string, error)
	}
	text interface {
		planBrief(ctx context.Context, o issue.Snapshot) (string, error)
	}
}

func (j *planJob) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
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
	brief, err := j.text.planBrief(ctx, o)
	if err != nil {
		return nil, err
	}
	rec := issue.Attempt{Role: config.RolePlanner, Profile: profile, EnvID: work.EnvID(), Started: started}
	ceilingRemainder := o.Ledger.CeilingRemainder() != nil
	if ceilingRemainder {
		rec.Purpose = issue.PurposeCeilingRemainder
	}

	var result plannerResult
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		result = plannerResult{}
		switch err := json.Unmarshal(run.Result, &result); {
		case err != nil:
			rec.Outcome, rec.Detail = issue.OutcomeFailed, "result does not match the schema: "+err.Error()
		case result.Status == issue.OutcomeStopped:
			problems := answers.ValidateNeed(rec.Role, result.Need)
			if len(problems) == 0 {
				rec.Stop(result.Need)
			}
			return problems, nil
		case result.Status == issue.OutcomeMet:
			return nil, j.met.Check(ctx, work.Dir(), result.Met, &rec)
		case result.Status != "plan" || strings.TrimSpace(result.Plan) == "":
			rec.Outcome, rec.Detail = issue.OutcomeFailed, "returned no plan"
		case ceilingRemainder && !issues.SameOutcome(result.ExcludedOutcome, o.Replan.Triage.MovedOutcome):
			rec.Outcome, rec.Detail = issue.OutcomeFailed, "The replacement plan must exclude the recorded moved outcome."
		default:
			rec.Outcome = issue.OutcomeDone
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
		return jobs.AskRepair(ctx, slot, work, &rec, turn, "result", reply, problems, read)
	})
	if err != nil {
		if repairing {
			return jobs.FailedRepair(ctx, rec, err)
		}
		return nil, err
	}
	if rec.Outcome != issue.OutcomeDone {
		return issue.Completed{rec}, nil
	}
	plan := issue.Plan{Started: rec.Started, Profile: rec.Profile, Text: result.Plan, Base: base, ExcludedOutcome: result.ExcludedOutcome}
	if ceilingRemainder {
		// Preserve the recorded quote for the scope check in remainderAction.
		plan.ExcludedOutcome = o.Replan.Triage.MovedOutcome
	}
	return recordedPlan{rec: rec, plan: plan}, nil
}

// recordedPlan stores a plan with the attempt that wrote it.
type recordedPlan struct {
	rec  issue.Attempt
	plan issue.Plan
}

func (r recordedPlan) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	issue.AddRecord(&d.Plans, r.plan, n, issue.KeyMarker(issue.KindPlan, issue.TimeKey(r.plan.Started)), renderPlan(r.plan))
	return nil
}

const maxPlanCommits = 20

func (s *Kindling) planHistory(ctx context.Context, n int, plan *issue.Plan, head string) issue.PlanHistory {
	if plan == nil || plan.Base == "" {
		return issue.PlanHistory{}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	history, err := readPlanHistory(s.ws.LiteralMirrorGit(ctx), plan, head, s.defaultRef())
	if err != nil {
		s.log.Warn("read merges since the plan", "issue", n, "base", plan.Base, "err", err)
		return issue.PlanHistory{}
	}
	return history
}

func readPlanHistory(git func(...string) ([]byte, error), plan *issue.Plan, head, defaultRef string) (issue.PlanHistory, error) {
	var history issue.PlanHistory
	common, err := git("merge-base", head, defaultRef)
	if err != nil {
		return history, err
	}
	end := strings.TrimSpace(string(common))
	if end == plan.Base {
		return history, nil
	}
	names := planFileNames(plan.Text)
	paths := make(map[string]bool)
	for _, tree := range []string{plan.Base, end} {
		entries, err := gitdiff.TreeEntries(git, tree)
		if err != nil {
			return history, err
		}
		for _, entry := range entries {
			if names[entry.Path] && gitdiff.RegularFileMode(entry.Mode) {
				paths[entry.Path] = true
			}
		}
	}
	if len(paths) == 0 {
		return history, nil
	}
	// A pathspec can also include descendants where a file became a directory.
	// Read the first-parent diffs in the same log and count only exact matches.
	args := []string{
		"log", "--first-parent", "--no-show-signature", "--diff-merges=first-parent",
		"--no-renames", "--name-only", "-z", "--format=%x00%H%x00%s", plan.Base + ".." + end, "--",
	}
	args = append(args, slices.Sorted(maps.Keys(paths))...)
	out, err := git(args...)
	if err != nil {
		return history, err
	}
	return matchingPlanCommits(string(out), paths)
}

func planFileNames(text string) map[string]bool {
	names := make(map[string]bool)
	for _, name := range strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_-./+@", r)
	}) {
		name = strings.TrimPrefix(strings.TrimPrefix(name, "/work/"), "./")
		names[strings.TrimRight(name, ".")] = true
	}
	return names
}

func matchingPlanCommits(log string, paths map[string]bool) (issue.PlanHistory, error) {
	var history issue.PlanHistory
	// Each record starts with a NUL, followed by the hash, subject and paths.
	// Git adds a newline before the first path in the NUL-delimited diff.
	for log != "" {
		header, marked := strings.CutPrefix(log, "\x00")
		hash, rest, hasHash := strings.Cut(header, "\x00")
		subject, rest, hasSubject := strings.Cut(rest, "\x00")
		if !marked || !hasHash || hash == "" || !hasSubject {
			return issue.PlanHistory{}, fmt.Errorf("invalid Git plan history record")
		}
		rest = strings.TrimPrefix(rest, "\n")
		commit := issue.PlanCommit{Hash: hash, Subject: subject}
		matches := false
		for rest != "" && rest[0] != 0 {
			path, next, ok := strings.Cut(rest, "\x00")
			if !ok {
				return issue.PlanHistory{}, fmt.Errorf("invalid Git plan history path")
			}
			if paths[path] {
				matches = true
				if history.Total < maxPlanCommits {
					commit.Paths = append(commit.Paths, path)
				}
			}
			rest = next
		}
		if matches {
			history.Total++
			if len(commit.Paths) > 0 {
				history.Commits = append(history.Commits, commit)
			}
		}
		log = rest
	}
	return history, nil
}

func writePlanHistory(b *strings.Builder, history issue.PlanHistory, author bool) {
	if len(history.Commits) == 0 {
		return
	}
	b.WriteString("\n## Merges since the plan\n\n")
	if author {
		b.WriteString("These commits landed after the plan was written. Check the parts of the plan that touch these files against the checkout. The plan's scope, design decisions and Done-when still bind. If repository evidence disproves a planned detail, correct it within those constraints and test the required behaviour. Stop with a `design` need if the correction requires a new design decision.\n\n")
	} else {
		b.WriteString("The plan predates these commits, which changed files it names.\n\n")
	}
	for _, commit := range history.Commits {
		fmt.Fprintf(b, "- `%s` %s", issue.ShortSHA(commit.Hash), issue.Neutralise(issue.OneLine(commit.Subject, 200)))
		for _, path := range commit.Paths {
			fmt.Fprintf(b, " %s", field.CodeSpan(issue.Neutralise(path)))
		}
		b.WriteByte('\n')
	}
	if omitted := history.Total - len(history.Commits); omitted > 0 {
		fmt.Fprintf(b, "\nOmitted %d of %d matching commits.\n", omitted, history.Total)
	}
}

// planStop records the one plan an unplanned issue gets in place of triage. The
// entry is its own replan decision: ledger.replan finds it, and the existing
// replan steps then run the planner and deliver the plan on the kept pull
// request or from the default branch. Nothing else is written, so the issue
// body and its comments are untouched.
//
// The ledger write is the only effect, and CompleteAttempt makes a repeat after
// a crash append nothing more: the entry names its own start as the decision it
// completes, and planFirst finds no second entry eligible once one exists.
func (s *Kindling) planStop(ctx context.Context, o observed, act action) error {
	started := time.Now()
	t := issue.Triage{Action: issue.TriageRedo, Reason: act.reason}
	target := &issue.TriageTarget{Stop: act.reason}
	if o.PR != nil && o.PR.State == "open" {
		t.PRDisposition = issue.PrKeep
		target.PR, target.Head = o.PR.Number, o.PR.Head.SHA
	}
	s.log.Info("planning before triage", "issue", o.Issue.Number, "reason", act.reason)
	err := s.appendAttempt(ctx, nil, o.Issue.Number, issue.Attempt{
		Role: issue.RoleKindling, Outcome: issue.OutcomeReplanned, Detail: "one plan before triage: " + act.reason, Started: started,
		Triage: &t, TriageTarget: target, Replan: &issue.ReplanCompletion{TriageStarted: started},
	})
	if err != nil {
		return err
	}
	s.sched.Add(o.Issue.Number)
	return nil
}
