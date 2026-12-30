package control

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// archReviewJob judges the scout's candidates and the repeated edits on the
// pull request head.
type archReviewJob struct {
	cfg    func() *config.Config
	base   func() string
	judges judges
	git    interface {
		blobReader
		Diff(ctx context.Context, dir, base string) (string, error)
		Marked(ctx context.Context, rev, marker string) ([]gitws.Mark, error)
		ChangeAdded(ctx context.Context, dir, base string) (map[string]map[int]bool, error)
		ChangesSince(ctx context.Context, dir, prev string) (string, error)
		LineChanges(ctx context.Context, from, head string, paths []string) (gitws.LineChanges, error)
	}
	text interface {
		archBrief(ctx context.Context, o issue.Snapshot, marks []gitws.Mark, moreAllowed, haveChanges bool, earlierInstances []issue.Instance) (string, error)
	}
	// spread reads the repeated edits and what the repository's windows recorded.
	spread interface {
		spreadBrief(ctx context.Context, o issue.Snapshot) (string, []spread.Evidence, error)
		unitContext(o issue.Snapshot, rendered int) string
	}
}

func (j *archReviewJob) run(ctx context.Context, c jobContext, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	profile, err := j.judges.profile(o, config.RoleArchitecture, o.Ledger.LastProfile(config.RoleArchitecture))
	if err != nil {
		return nil, err
	}
	rec := issue.Attempt{Role: config.RoleArchitecture, Profile: profile, Head: head, Started: time.Now(), PlanStarted: o.PlanScope(), PR: o.PR.Number}
	work, err := c.open(ctx, head)
	if err != nil {
		return nil, err
	}
	diff, err := j.git.Diff(ctx, work.dir(), j.base())
	if err != nil {
		return nil, err
	}
	rec.EnvID = work.envID()
	marks, err := j.git.Marked(ctx, head, j.cfg().Architecture.Marker)
	if err != nil {
		return nil, err
	}
	moreAllowed := o.ScoutReport != nil && len(o.ScoutReport.Candidates) > 0 && !o.ScoutRan(head, issue.ScoutMore)
	if o.ScoutReport == nil {
		o.ScoutReport = &issue.ScoutReport{}
	}
	rec.Candidates = len(o.ScoutReport.Candidates)
	rec.SpreadCandidates = o.SpreadHead.Candidates
	rec.SpreadDiscarded = o.SpreadHead.Discarded
	spreadText, evidence, err := j.spread.spreadBrief(ctx, o)
	if err != nil {
		return nil, err
	}
	files := map[string]string{"diff.patch": diff}
	added, err := j.git.ChangeAdded(ctx, work.dir(), j.base())
	if err != nil {
		return nil, err
	}
	check := instanceCheck{added: added, moreAllowed: moreAllowed}
	for _, c := range o.ScoutReport.Candidates {
		for _, site := range c.Sites {
			check.sites = append(check.sites, site.At)
		}
	}
	if earlier := o.LatestJudged; earlier != nil {
		if o.Ledger.KeptChange(head, earlier.Head) {
			check.judgedOnHead = o.JudgedOnHead
		} else {
			check.earlier = slices.Clone(earlier.Instances)
			changes, err := j.git.ChangesSince(ctx, work.dir(), earlier.Head)
			if err != nil {
				return nil, err
			}
			files["changes.patch"] = changes
			check.since = gitws.AddedLines(changes)

			paths := map[string]bool{}
			for _, in := range check.earlier {
				if in.Decision == decisionConsolidate {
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
				if in.Decision == decisionConsolidate {
					in.Existing = currentLocations(shifts, in.Existing)
				}
			}
		}
	}
	_, haveChanges := files["changes.patch"]
	brief, err := j.text.archBrief(ctx, o, marks, moreAllowed, haveChanges, check.earlier)
	if err != nil {
		return nil, err
	}

	brief += spreadText + j.spread.unitContext(o, len(spreadText))

	var result archResult
	var judgedLines []string
	read := func(run jobReply) ([]string, error) {
		result = archResult{}
		if !readArchitectureResult(&rec, run, &result) {
			return nil, nil
		}
		counts := headLines{ws: j.git, ctx: ctx, rev: head, counts: map[string]int{}, contents: map[string][]string{}}
		if result.Status == "judged" {
			for _, in := range result.Instances {
				counts.read(in.Added.Path)
				for _, at := range in.Existing {
					counts.read(at.Path)
				}
			}
		}
		check.lines = counts.counts
		problems := validateInstances(check, result)
		if result.Status == issue.OutcomeMore {
			if len(result.SpreadAnswers) != 0 {
				problems = append(problems, "more requires empty spread_answers")
			}
		} else {
			problems = append(problems, spread.ValidateAnswers(evidence, result.SpreadAnswers, func(a roles.SpreadAnswer) error {
				_, err := spreadDraft(a, rec.SpreadCandidates, o.PR.Number)
				return err
			})...)
		}
		if result.Status == "judged" && len(problems) == 0 && len(rec.SpreadCandidates) > 0 {
			display := rec
			display.Outcome, display.Detail, display.Instances = issue.OutcomeStructured, result.Summary, result.Instances
			display.SpreadAnswers = result.SpreadAnswers
			if len(renderArchitecture(display)) > issue.MaxCommentBody-1024 {
				problems = append(problems, "the combined architectural judgment exceeds the comment bound; shorten the answers")
			}
		}
		if result.Status == "judged" && len(problems) == 0 && counts.err == nil {
			judgedLines = make([]string, len(result.Instances))
			for i, in := range result.Instances {
				judgedLines[i] = strings.TrimSpace(counts.contents[in.Added.Path][in.Added.Line-1])
			}
		}
		return problems, counts.err
	}
	err = c.withSlot(ctx, func(slot jobSlot) error {
		return askChecked(ctx, slot, work, &rec, jobTurn{text: brief, files: files}, read)
	})
	if err != nil {
		return failedRepair(ctx, rec, err)
	}
	if rec.Outcome != "" {
		// A failed judgment is shown only where it settles repeated edits.
		return recordedJudgment{pr: o.PR.Number, rec: rec, show: len(rec.SpreadCandidates) > 0}, nil
	}

	if result.Status == issue.OutcomeMore {
		rec.Outcome, rec.Detail = issue.OutcomeMore, result.More
	} else {
		rec.Outcome, rec.Detail, rec.Instances = issue.OutcomeStructured, result.Summary, result.Instances
		rec.JudgedLines = judgedLines
		rec.SpreadAnswers = result.SpreadAnswers
	}
	return recordedJudgment{pr: o.PR.Number, rec: rec, show: true}, nil
}

// recordedJudgment stores a judgment's attempt and, with show, its display on the
// pull request.
type recordedJudgment struct {
	pr   int
	rec  issue.Attempt
	show bool
}

func (r recordedJudgment) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	if r.show {
		addArchitectures(d, r.pr, r.rec)
	}
	return nil
}

func readArchitectureResult(rec *issue.Attempt, run jobReply, result any) bool {
	rec.Outcome, rec.Detail = run.outcome, run.detail
	if rec.Outcome != "" {
		return false
	}
	if err := json.Unmarshal(run.result, result); err != nil {
		rec.Outcome, rec.Detail = issue.OutcomeFailed, "result does not match the schema: "+err.Error()
		return false
	}
	return true
}

type blobReader interface {
	BlobLines(ctx context.Context, rev, path string) ([]string, bool, error)
}

// headLines memoizes reads during validation and retains the first git error.
type headLines struct {
	ws       blobReader
	ctx      context.Context
	rev      string
	counts   map[string]int
	contents map[string][]string // retained for decisions that validate or record line text
	err      error
}

func (h *headLines) read(path string) {
	if _, ok := h.counts[path]; ok || h.err != nil {
		return
	}
	lines, _, err := h.ws.BlobLines(h.ctx, h.rev, path)
	h.err = err
	h.counts[path] = len(lines)
	if h.contents != nil {
		h.contents[path] = lines
	}
}

func (h *headLines) headLine(path string, line int) (string, bool) {
	h.read(path)
	lines := h.contents[path]
	if line < 1 || line > len(lines) {
		return "", false
	}
	return strings.TrimSuffix(lines[line-1], "\n"), true
}
