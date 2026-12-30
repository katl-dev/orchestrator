package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
)

// mergedFilingRefusal uses the ordinary hold path once. After its release a
// second refusal records the terminal outcome for this merged head, leaving
// the source open for manual resolution.
func (s *Kindling) mergedFilingRefusal(ctx context.Context, o observed, r filing.Refusal, hold func(ledger.Statement) error) error {
	if o.Ledger.ReleasedFilingHold(o.PR.Head.SHA) {
		return s.appendAttempt(ctx, nil, o.Issue.Number, ledger.Attempt{
			Role: ledger.RoleKindling, Outcome: ledger.OutcomeFilingRefused, Head: o.PR.Head.SHA,
			Started: time.Now(), Detail: r.Error(),
		})
	}
	return hold(fixedStatement(ledger.CauseDrafts, r.Error()))
}

// CheckResultDrafts returns what an author must correct before its turn ends: a
// report when the drafts are more than limit, cannot be filed, reuse the key of
// a draft in kept or are too long for the comment that keeps them, and "" when
// they can be filed.
func (s *Kindling) CheckResultDrafts(ctx context.Context, n int, role string, drafts []issue.Draft, limit int, kept []issue.Draft) (report string, err error) {
	refused := func(why string) string {
		return fmt.Sprintf("Your result's drafts cannot be filed: %s. Correct the drafts and end your turn with the result again.", why)
	}
	// Deliberate duplication: washupProblems in roles/validate.go also enforces
	// a configured draft cap. Share the check when both paths use the same
	// rules for counting drafts already in force against the cap.
	// A result with no drafts adds nothing, so a set already over the cap does
	// not refuse it.
	if len(drafts) > 0 && len(kept)+len(drafts) > limit {
		if len(kept) > 0 {
			return refused(fmt.Sprintf("%d in force and %d returned make %d drafts; the limit is %d for the whole set", len(kept), len(drafts), len(kept)+len(drafts), limit)), nil
		}
		return refused(fmt.Sprintf("%d drafts; the limit is %d", len(drafts), limit)), nil
	}
	if _, err := s.filer.CheckDrafts(ctx, n, drafts); err != nil {
		var r filing.Refusal
		if errors.As(err, &r) {
			return refused(r.Error()), nil
		}
		return "", err
	}
	if key, ok := reusedKey(drafts, kept); ok {
		return refused(fmt.Sprintf("draft %q reuses the key of a draft in force", key)), nil
	}
	d := issue.AttemptDrafts{Drafts: drafts}
	size := len(issue.RenderDrafts(role, d)) + len(issue.KeyMarker(issue.KindDrafts, ledger.TimeKey(d.Started))) + len("\n\n\n")
	if size > issue.MaxCommentBody {
		return fmt.Sprintf("Your result's drafts are %d characters once recorded, and at most %d fit in the comment that keeps the drafts. Shorten the bodies or workflows, then end your turn with the result again.", size, issue.MaxCommentBody), nil
	}
	return "", nil
}

// fileMerged files the drafts of a merged pull request, then closes its issue,
// also when there is nothing to file. A design's drafts come from the design
// issue, which stays their source. On other issues, the author and review
// follow-ups are filed as one batch from the pull request. Each step finds its
// own earlier effect: filing finds the issues by key and the parents and
// links by reading GitHub, the closing comment is found by its marker, and a
// recorded completion ends filing for this merge.
func (s *Kindling) fileMerged(ctx context.Context, o observed, hold func(ledger.Statement) error) error {
	n := o.Issue.Number
	source, drafts := o.PR.Number, o.mergedDrafts()
	note, what := fmt.Sprintf("_Filed by kindling from #%d, the pull request for #%d._", source, n), "The pull request"
	if o.Design() {
		source = n
		note, what = fmt.Sprintf("_Filed by kindling from the design of #%d._", n), "The design"
		// The designer drafts each task to a plan's standard.
		drafts = slices.Clone(drafts)
		for i := range drafts {
			drafts[i].NoPlan = true
		}
	}
	var hooks []filing.Hooks
	if slices.ContainsFunc(drafts, func(d issue.Draft) bool { return d.ReviewOrigin != nil }) {
		hooks = append(hooks, filing.Hooks{Verify: func(stood []filing.Standing) error {
			return s.filer.RecordFollowUps(n, source, drafts, stood)
		}})
	}
	stood, err := s.filer.File(ctx, source, n, note, drafts, hooks...)
	var r filing.Refusal
	if errors.As(err, &r) {
		return s.mergedFilingRefusal(ctx, o, r, hold)
	} else if err != nil {
		return err
	}

	// Record the squash evidence for the window, and bind spread answers
	// covered by existing work or duplicate drafts to their standing issues.
	// Assignment by PR and correction key makes the recording safe to repeat.
	var spreadCoverage []string
	if o.spreadMerged != nil {
		if err := s.store.Edit(n, func(doc *issue.Document) {
			if doc.SpreadMerges == nil {
				doc.SpreadMerges = map[int]issue.SpreadMerge{}
			}
			merged := *o.spreadMerged
			merged.Cohorts = doc.SpreadMerges[o.PR.Number].Cohorts
			if len(o.spreadBindings) == 0 {
				doc.SpreadMerges[o.PR.Number] = merged
				return
			}
			if doc.Filed == nil {
				doc.Filed = map[int]map[string]int{}
			}
			if doc.Filed[source] == nil {
				doc.Filed[source] = map[string]int{}
			}
			if doc.SpreadPaths == nil {
				doc.SpreadPaths = map[int]map[string][]string{}
			}
			if doc.SpreadPaths[source] == nil {
				doc.SpreadPaths[source] = map[string][]string{}
			}
			for _, binding := range o.spreadBindings {
				number := binding.Issue
				if binding.DuplicateKey != "" {
					number = doc.Filed[source][binding.DuplicateKey]
				}
				covered := number > 0
				if number == 0 {
					number = doc.Filed[source][binding.Key]
				}
				if number > 0 {
					doc.Filed[source][binding.Key] = number
					doc.SpreadPaths[source][binding.Key] = binding.Paths
					if merged.Cohorts == nil {
						merged.Cohorts = map[string][]spread.HeadIdentity{}
					}
					merged.Cohorts[binding.Key] = binding.Cohort
					if covered {
						spreadCoverage = append(spreadCoverage, fmt.Sprintf("- Spread correction %s is covered by #%d.", binding.Key, number))
					}
				}
			}
			doc.SpreadMerges[o.PR.Number] = merged
		}); err != nil {
			return err
		}
	}

	if len(o.unassignedDrafts) > 0 && !slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Outcome == ledger.OutcomeReleased && a.Head == o.PR.Head.SHA
	}) {
		var facts strings.Builder
		fmt.Fprintf(&facts, "No recorded author wrote the merged head %s. These drafts may still need filing:\n", issue.ShortSHA(o.PR.Head.SHA))
		for _, d := range o.unassignedDrafts {
			fmt.Fprintf(&facts, "\n- %s (key %s)", d.Title, d.Key)
		}
		return hold(fixedStatement(ledger.CauseUnassignedDrafts, facts.String()))
	}

	var b strings.Builder
	if len(stood) == 0 {
		fmt.Fprintf(&b, "%s merged in #%d and creates no issues.", what, o.PR.Number)
	} else {
		fmt.Fprintf(&b, "%s merged in #%d, and kindling filed the issues it creates:\n\n", what, o.PR.Number)
	}
	for i, st := range stood {
		fmt.Fprintf(&b, "- #%d %s", st.Issue.Number, issue.Neutralise(ledger.OneLine(st.Issue.Title, 200)))
		if st.Matched {
			fmt.Fprintf(&b, " (an existing issue stands for draft %q)", drafts[i].Key)
		}
		b.WriteString("\n")
	}
	for _, coverage := range spreadCoverage {
		fmt.Fprintf(&b, "\n%s", coverage)
	}
	for _, unfiled := range o.spreadUnfiled {
		fmt.Fprintf(&b, "\n- Spread correction unfiled (%s).", unfiled)
	}
	if err := s.publishClosing(ctx, n, b.String(), nil, &ledger.Completion{PR: o.PR.Number}); err != nil {
		return err
	}
	s.log.Info("closing merged issue", "issue", n, "pr", o.PR.Number, "drafts", len(stood))
	return s.closeCompletedIssue(ctx, n)
}

// reusedKey returns the key of the first draft that has the key of a draft in
// kept.
func reusedKey(drafts, kept []issue.Draft) (string, bool) {
	for _, d := range drafts {
		if slices.ContainsFunc(kept, func(k issue.Draft) bool { return k.Key == d.Key }) {
			return d.Key, true
		}
	}
	return "", false
}

// reviewFollowUps returns the drafts of the follow-up findings of the last
// review of the pull request's head, in finding order, and none when no review
// is of that head. An earlier head's review is not filed, because what it asked
// for may already be in the change.
func reviewFollowUps(o issue.Snapshot) []issue.Draft {
	for i := len(o.Reviews) - 1; i >= 0; i-- {
		r := o.Reviews[i]
		if r.Head != o.PR.Head.SHA {
			continue
		}
		var drafts []issue.Draft
		for j, f := range r.Findings {
			if !f.FilesFollowUp() {
				continue
			}
			d := *f.Draft
			d.ReviewOrigin = &issue.ReviewFollowUpOrigin{
				Head: r.Head, Round: i + 1, Finding: j + 1, At: f.Location,
				Exclusion: reviewFollowUpExclusion(r, f),
			}
			if f.DraftEvidence != nil {
				d.ReviewOrigin.CoveredSites = f.DraftEvidence.CoveredSites
			}
			sites := map[ledger.Location]bool{f.Location: true}
			for _, site := range d.ReviewOrigin.CoveredSites {
				sites[site] = true
			}
			if f.Verified != nil {
				for _, site := range f.Verified.Elsewhere {
					sites[site] = true
				}
			}
			d.ReviewOrigin.AdditionalSites = len(sites) - 1
			drafts = append(drafts, d)
		}
		return drafts
	}
	return nil
}

func reviewFollowUpExclusion(r issue.Review, f issue.Finding) string {
	switch {
	case r.Risky || r.ReviewerRole == config.RoleRiskyReviewer:
		return "risky-review"
	case r.ReviewerRole == "" || r.Head == "" || f.DraftEvidence == nil || f.Verified == nil || f.Path == "" || f.Line <= 0:
		return "missing-review-provenance"
	case r.ReviewerRole != config.RoleReviewer:
		return "non-ordinary-review"
	case f.DraftEvidence.Members != 1:
		return "grouped-findings"
	case f.Disposition == reviewpolicy.ArchitectureFollowUp:
		return "architectural-finding"
	case f.Capped:
		return "capped-blocker"
	case f.Disposition != reviewpolicy.FollowUp:
		return "non-follow-up-disposition"
	case len(f.DraftEvidence.CoveredSites) > 0:
		return "covered-findings"
	case len(f.Verified.Elsewhere) > 0:
		return "additional-sites"
	default:
		return f.DraftEvidence.Exclusion
	}
}
