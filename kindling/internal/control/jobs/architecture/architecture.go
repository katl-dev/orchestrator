// Package architecture judges the scout's candidates and the repeated edits on
// a pull request's head. Whether a head is judged, how repeated edits are measured,
// and what is filed from a judgment are not its decisions.
package architecture

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Job is the architectural review.
type Job struct {
	cfg     func() *config.Config
	base    func() string
	judges  judges.Chooser
	git     tree
	text    issueText
	tracker tracker
	trusts  func(login string) bool
	rows    UnitRows
	log     *slog.Logger
}

// tree is the Git that the review reads.
type tree interface {
	answers.BlobReader
	ChangeAdded(ctx context.Context, dir, base string) (map[string]map[int]bool, error)
	ChangesSince(ctx context.Context, dir, prev string) (string, error)
	Diff(ctx context.Context, dir, base string) (string, error)
	LineChanges(ctx context.Context, from, head string, paths []string) (gitws.LineChanges, error)
	Marked(ctx context.Context, rev, marker string) ([]gitws.Mark, error)
}

type issueText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
}

type tracker interface {
	Items(ctx context.Context, since time.Time) ([]github.Issue, error)
}

// UnitRows returns the rows the latest default-branch window recorded for units,
// the window's end and the issue recorded for each row. found is false when the
// window has no comparable rows.
type UnitRows func() (end string, units []spread.Signal, issueOf func(spread.Key) int, found bool, err error)

// New returns the architectural review. base names the ref a change is compared
// against. trusts reports whether text by login may reach a model.
func New(
	cfg func() *config.Config, base func() string, log *slog.Logger, chooser judges.Chooser, git tree, text issueText,
	items tracker, trusts func(login string) bool, rows UnitRows,
) *Job {
	return &Job{cfg: cfg, base: base, log: log, judges: chooser, git: git, text: text, tracker: items, trusts: trusts, rows: rows}
}

// Run judges the head of o's pull request.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	profile, err := j.judges.Profile(o, config.RoleArchitecture, o.Ledger.LastProfile(config.RoleArchitecture))
	if err != nil {
		return nil, err
	}
	rec := ledger.Attempt{Role: config.RoleArchitecture, Profile: profile, Head: head, Started: time.Now(), PlanStarted: o.PlanScope(), PR: o.PR.Number}
	work, err := c.Open(ctx, head)
	if err != nil {
		return nil, err
	}
	diff, err := j.git.Diff(ctx, work.Dir(), j.base())
	if err != nil {
		return nil, err
	}
	rec.EnvID = work.EnvID()
	marks, err := j.git.Marked(ctx, head, j.cfg().Architecture.Marker)
	if err != nil {
		return nil, err
	}
	incomplete := o.Ledger.IncompleteArchitecture(head, o.PlanScope()) != nil
	if incomplete {
		// A spread judgment can still run after the scout's review is exhausted.
		o.ScoutReport = nil
	}
	moreAllowed := o.ScoutReport != nil && len(o.ScoutReport.Candidates) > 0 && !o.ScoutRan(head, issue.ScoutMore)
	if o.ScoutReport == nil {
		o.ScoutReport = &issue.ScoutReport{}
	}
	rec.Candidates = len(o.ScoutReport.Candidates)
	rec.SpreadCandidates = o.SpreadHead.Candidates
	rec.SpreadDiscarded = o.SpreadHead.Discarded
	spreadText, evidence, err := j.SpreadBrief(ctx, o)
	if err != nil {
		return nil, err
	}
	var changes *string
	added, err := j.git.ChangeAdded(ctx, work.Dir(), j.base())
	if err != nil {
		return nil, err
	}
	check := instanceCheck{added: added, moreAllowed: moreAllowed, classify: j.cfg().Architecture.Classify}
	for _, c := range o.ScoutReport.Candidates {
		for _, site := range c.Sites {
			check.sites = append(check.sites, site.At)
		}
	}
	if earlier := o.LatestJudged; earlier != nil && !incomplete {
		if o.Ledger.KeptChange(head, earlier.Head) {
			check.judgedOnHead = o.JudgedOnHead
		} else {
			check.earlier = slices.Clone(earlier.Instances)
			since, err := j.git.ChangesSince(ctx, work.Dir(), earlier.Head)
			if err != nil {
				return nil, err
			}
			changes = &since
			check.since = gitws.AddedLines(since)

			paths := map[string]bool{}
			for _, in := range check.earlier {
				if in.Decision == ledger.DecisionConsolidate {
					for _, at := range in.Existing {
						paths[at.Path] = true
					}
				}
			}
			shifts, err := j.git.LineChanges(ctx, earlier.Head, head, slices.Sorted(maps.Keys(paths)))
			if err != nil {
				return nil, err
			}
			for i := range check.earlier {
				in := &check.earlier[i]
				if in.Decision == ledger.DecisionConsolidate {
					in.Existing = answers.CurrentLocations(shifts, in.Existing)
				}
			}
		}
	}
	b, err := j.brief(ctx, o, marks, moreAllowed, diff, changes, check.earlier)
	if err != nil {
		return nil, err
	}
	if incomplete {
		b.Task("The scout review did not complete. Judge only the spread candidates and return an empty instances array.")
	}
	b.Text("%s", spreadText+j.unitContext(o, len(spreadText)))
	brief, files := b.Turn()

	var answer result
	var judgedLines []string
	read := func(run jobs.Reply) ([]string, error) {
		answer = result{}
		if !answers.Decode(&rec, run, &answer) {
			return nil, nil
		}
		if incomplete && len(answer.Instances) > 0 {
			return []string{"instances: use an empty array because only spread candidates are being judged"}, nil
		}
		counts := answers.HeadLines{Git: j.git, Ctx: ctx, Rev: head, Counts: map[string]int{}, Contents: map[string][]string{}}
		if answer.Status == "judged" {
			for _, in := range answer.Instances {
				counts.Read(in.Added.Path)
				for _, at := range in.Existing {
					counts.Read(at.Path)
				}
				if in.Agreement != nil {
					counts.Read(in.Agreement.Path)
				}
				if in.Repair != nil {
					for _, retirement := range in.Repair.Retire {
						counts.Read(retirement.Path)
					}
					for _, caller := range in.Repair.Callers {
						counts.Read(caller.Path)
					}
				}
			}
		}
		check.lines = counts.Counts
		check.contents = counts.Contents
		problems := validateInstances(check, answer)
		if answer.Status == ledger.OutcomeMore {
			if len(answer.SpreadAnswers) != 0 {
				problems = append(problems, "more requires empty spread_answers")
			}
		} else {
			problems = append(problems, spread.ValidateAnswers(evidence, answer.SpreadAnswers, func(a roles.SpreadAnswer) error {
				_, err := consolidation.SpreadDraft(a, rec.SpreadCandidates, o.PR.Number)
				return err
			})...)
		}
		if answer.Status == "judged" && len(problems) == 0 && len(rec.SpreadCandidates) > 0 {
			display := rec
			display.Outcome, display.Detail, display.Instances = ledger.OutcomeStructured, answer.Summary, answer.Instances
			display.SpreadAnswers = answer.SpreadAnswers
			if len(issue.RenderArchitecture(display)) > issue.MaxCommentBody-1024 {
				problems = append(problems, "the combined architectural judgment exceeds the comment bound; shorten the answers")
			}
		}
		if answer.Status == "judged" && len(problems) == 0 && counts.Err == nil {
			judgedLines = make([]string, len(answer.Instances))
			for i, in := range answer.Instances {
				judgedLines[i] = strings.TrimSpace(counts.Contents[in.Added.Path][in.Added.Line-1])
			}
		}
		return problems, counts.Err
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, work, &rec, jobs.Turn{Text: brief, Files: files}, read)
	})
	if err != nil {
		return jobs.FailedRepair(ctx, rec, err)
	}
	if rec.Outcome != "" {
		// A failed judgment is shown only where it settles repeated edits.
		return judged{pr: o.PR.Number, rec: rec, show: len(rec.SpreadCandidates) > 0}, nil
	}

	if answer.Status == ledger.OutcomeMore {
		rec.Outcome, rec.Detail = ledger.OutcomeMore, answer.More
	} else {
		rec.Outcome, rec.Detail, rec.Instances = ledger.OutcomeStructured, answer.Summary, answer.Instances
		rec.JudgedLines = judgedLines
		rec.SpreadAnswers = answer.SpreadAnswers
	}
	return judged{pr: o.PR.Number, rec: rec, show: true}, nil
}

// judged stores a judgment's attempt and, with show, its display on the
// pull request.
//
// Deliberate duplication: recordedJudgment in control's delivery_test.go stores the
// same. Join them if that test can run the job.
type judged struct {
	pr   int
	rec  ledger.Attempt
	show bool
}

func (r judged) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	if r.show {
		d.AddArchitectures(r.pr, r.rec)
	}
	return nil
}
