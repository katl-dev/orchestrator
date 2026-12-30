// Package scout searches a pull request's head for existing code like what
// the change adds. Whether a head is scouted, and what the architectural
// review makes of the report, are not its decisions.
package scout

import (
	"context"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Job is the scout.
type Job struct {
	cfg  func() *config.Config
	base func() string
	git  tree
	text issueText
}

// tree is the Git that the scout reads.
type tree interface {
	answers.BlobReader
	Ancestor(ctx context.Context, dir, a, b string) (bool, error)
	ChangeAdded(ctx context.Context, dir, base string) (map[string]map[int]bool, error)
	ChangesSince(ctx context.Context, dir, prev string) (string, error)
	Diff(ctx context.Context, dir, base string) (string, error)
	Marked(ctx context.Context, rev, marker string) ([]gitws.Mark, error)
	Matching(ctx context.Context, dir string, patterns []string) (map[string]bool, error)
}

type issueText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
}

// New returns the scout. base names the ref a change is compared against.
func New(cfg func() *config.Config, base func() string, git tree, text issueText) *Job {
	return &Job{cfg: cfg, base: base, git: git, text: text}
}

// Order is what the loop decided when it chose the scout.
type Order struct {
	Trigger string // why this head is scouted
	Line    string // what the architectural review found missing from the last report
}

// With is the scout run for o.
func (j *Job) With(o Order) jobs.Job { return ordered{j, o} }

type ordered struct {
	*Job
	Order
}

func (j ordered) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	rec := ledger.Attempt{Role: config.RoleScout, Profile: j.profile(o), Head: head, Started: time.Now(), PlanStarted: o.PlanScope(), Trigger: j.Trigger}
	work, err := c.Open(ctx, head)
	if err != nil {
		return nil, err
	}
	diff, err := j.git.Diff(ctx, work.Dir(), j.base())
	if err != nil {
		return nil, err
	}
	files := map[string]string{"diff.patch": diff}
	if o.Scout != nil {
		// The scouted head must still be an ancestor: after a rebase the
		// changes since it would mix in the default branch's work.
		descends, err := j.git.Ancestor(ctx, work.Dir(), o.Scout.Head, "HEAD")
		if err != nil {
			return nil, err
		}
		if descends {
			changes, err := j.git.ChangesSince(ctx, work.Dir(), o.Scout.Head)
			if err != nil {
				return nil, err
			}
			files["changes.patch"] = changes
		}
	}
	marks, err := j.git.Marked(ctx, head, j.cfg().Architecture.Marker)
	if err != nil {
		return nil, err
	}
	_, haveChanges := files["changes.patch"]
	brief, err := j.brief(ctx, o, marks, haveChanges)
	if err != nil {
		return nil, err
	}
	added, err := j.git.ChangeAdded(ctx, work.Dir(), j.base())
	if err != nil {
		return nil, err
	}
	docs, err := j.git.Matching(ctx, work.Dir(), j.cfg().Architecture.Docs)
	if err != nil {
		return nil, err
	}

	var found result
	read := func(reply jobs.Reply) ([]string, error) {
		found = result{}
		if !answers.Decode(&rec, reply, &found) {
			return nil, nil
		}
		counts := answers.HeadLines{Git: j.git, Ctx: ctx, Rev: head, Counts: map[string]int{}}
		for _, c := range found.Candidates {
			counts.Read(c.Added.Path)
			for _, site := range c.Sites {
				counts.Read(site.At.Path)
				for _, at := range site.Callers {
					counts.Read(at.Path)
				}
			}
			for _, at := range c.Designs {
				counts.Read(at.Path)
			}
		}
		rec.Outcome = ledger.OutcomeDone
		kept, problems := validateCandidates(counts.Counts, added, docs, found.Candidates)
		found.Candidates = kept
		return problems, counts.Err
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, work, &rec, jobs.Turn{Text: brief, Files: files}, read)
	})
	if err != nil {
		return jobs.FailedRepair(ctx, rec, err)
	}
	if rec.Outcome != ledger.OutcomeDone {
		return issue.Completed{rec}, nil
	}

	rec.Candidates = len(found.Candidates)
	report := issue.ScoutReport{Started: rec.Started, Head: head, Searched: found.Searched, Candidates: found.Candidates}
	return scouted{pr: o.PR.Number, report: report, rec: rec}, nil
}

// scouted stores a finished report with the attempt that produced it.
//
// Deliberate duplication: scouted in control's architecture_test.go stores the
// same. Join them if those tests can run the scout.
type scouted struct {
	pr     int
	report issue.ScoutReport
	rec    ledger.Attempt
}

func (r scouted) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	d.EditPR(r.pr, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Scouts, r.report, r.pr, issue.KeyMarker(issue.KindScout, ledger.TimeKey(r.report.Started)), render(r.report))
	})
	return nil
}

func (j *Job) profile(o issue.Snapshot) string {
	misses := o.Ledger.SincePlan(o.PlanScope(), func(a ledger.Attempt) bool {
		return a.Role == config.RoleArchitecture && a.Outcome == ledger.OutcomeMore && a.Class().Active(ledger.KindJudge)
	})
	return jobs.Escalate(o.Ledger, config.RoleScout, j.cfg().Roles[config.RoleScout].Profiles, misses)
}
