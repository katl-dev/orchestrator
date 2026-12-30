package control

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// scoutJob searches a pull request's head for existing code like what the
// change adds.
type scoutJob struct {
	cfg  func() *config.Config
	base func() string
	git  scoutGit
	text interface {
		issueText(ctx context.Context, o issue.Snapshot) (string, error)
	}
}

// scoutGit is the Git that the scout reads.
type scoutGit interface {
	blobReader
	Ancestor(ctx context.Context, dir, a, b string) (bool, error)
	ChangeAdded(ctx context.Context, dir, base string) (map[string]map[int]bool, error)
	ChangesSince(ctx context.Context, dir, prev string) (string, error)
	Diff(ctx context.Context, dir, base string) (string, error)
	Marked(ctx context.Context, rev, marker string) ([]gitws.Mark, error)
	Matching(ctx context.Context, dir string, patterns []string) (map[string]bool, error)
}

// scoutOrder is what the loop decided when it chose the scout.
type scoutOrder struct {
	trigger string // why this head is scouted
	line    string // what the architectural review found missing from the last report
}

func (j *scoutJob) with(o scoutOrder) jobs.Job { return &scoutWork{j, o} }

type scoutWork struct {
	*scoutJob
	scoutOrder
}

func (j scoutWork) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	rec := issue.Attempt{Role: config.RoleScout, Profile: j.profile(o), Head: head, Started: time.Now(), PlanStarted: o.PlanScope(), Trigger: j.trigger}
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

	var result scoutResult
	read := func(reply jobs.Reply) ([]string, error) {
		result = scoutResult{}
		if !readArchitectureResult(&rec, reply, &result) {
			return nil, nil
		}
		counts := headLines{ws: j.git, ctx: ctx, rev: head, counts: map[string]int{}}
		for _, c := range result.Candidates {
			counts.read(c.Added.Path)
			for _, site := range c.Sites {
				counts.read(site.At.Path)
				for _, at := range site.Callers {
					counts.read(at.Path)
				}
			}
			for _, at := range c.Designs {
				counts.read(at.Path)
			}
		}
		rec.Outcome = issue.OutcomeDone
		kept, problems := validateCandidates(counts.counts, added, docs, result.Candidates)
		result.Candidates = kept
		return problems, counts.err
	}
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		return jobs.AskChecked(ctx, slot, work, &rec, jobs.Turn{Text: brief, Files: files}, read)
	})
	if err != nil {
		return jobs.FailedRepair(ctx, rec, err)
	}
	if rec.Outcome != issue.OutcomeDone {
		return issue.Completed{rec}, nil
	}

	rec.Candidates = len(result.Candidates)
	report := issue.ScoutReport{Started: rec.Started, Head: head, Searched: result.Searched, Candidates: result.Candidates}
	return scouted{pr: o.PR.Number, report: report, rec: rec}, nil
}

// scouted stores a finished report with the attempt that produced it.
type scouted struct {
	pr     int
	report issue.ScoutReport
	rec    issue.Attempt
}

func (r scouted) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	d.EditPR(r.pr, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Scouts, r.report, r.pr, issue.KeyMarker(issue.KindScout, issue.TimeKey(r.report.Started)), renderScoutReport(r.report))
	})
	return nil
}

func (j scoutWork) brief(ctx context.Context, o issue.Snapshot, marks []gitws.Mark, haveChanges bool) (string, error) {
	text, err := j.text.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, "\n# Task\n\nScout pull request #%d for existing code that does what its change adds. /work is the read-only head. /launch/diff.patch shows what the change adds against the merge base.\n", o.PR.Number)
	if haveChanges {
		b.WriteString("The changes since the last scout report are in /launch/changes.patch.\n")
	}
	if j.line != "" {
		fmt.Fprintf(&b, "\nSearch for what this finding identified as missing from the report.\n\n%s\n", j.line)
	}
	if len(marks) > 0 {
		b.WriteString("\n## Recorded duplications\n\n")
		for _, m := range marks {
			fmt.Fprintf(&b, "%s:%d: %s\n", m.Path, m.Line, m.Text)
		}
	}
	return b.String(), nil
}

func (j *scoutJob) profile(o issue.Snapshot) string {
	misses := o.Ledger.SincePlan(o.PlanScope(), func(a issue.Attempt) bool {
		return a.Role == config.RoleArchitecture && a.Outcome == issue.OutcomeMore && a.Class().Active(issue.KindJudge)
	})
	return jobs.Escalate(o.Ledger, config.RoleScout, j.cfg().Roles[config.RoleScout].Profiles, misses)
}
