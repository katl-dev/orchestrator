package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
)

// retiredDraftKeys reads the old identities for the filing-registration
// migration. Closure filings qualify their keys with the triage attempt.
func retiredDraftKeys(data []byte) (map[string]bool, map[string]bool, error) {
	type storedSet struct {
		Drafts []issue.StoredDraft `json:"drafts"`
	}
	var doc struct {
		Ledger             issue.Ledger                     `json:"ledger"`
		Drafts             []issue.DisplayRecord[storedSet] `json:"drafts"`
		ClosureAssessments []issue.DisplayRecord[storedSet] `json:"closure_assessments"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, err
	}
	keys, closureKeys := map[string]bool{}, map[string]bool{}
	for _, rec := range doc.Drafts {
		for _, d := range rec.Value.Drafts {
			if d.Retired {
				keys[d.Key] = true
			}
		}
	}
	for _, rec := range doc.ClosureAssessments {
		for _, a := range doc.Ledger.Attempts {
			if rec.Display.Marker != issue.KeyMarker(issue.KindClosure, issue.TimeKey(a.Started)) {
				continue
			}
			for _, d := range rec.Value.Drafts {
				if d.Retired {
					closureKeys[closureDraftKey(a.Started, d.Key)] = true
				}
			}
		}
	}
	return keys, closureKeys, nil
}

// checkResultDrafts returns what an author must correct before its turn ends: a
// report when the drafts are more than limit, cannot be filed, reuse the key of
// a draft in kept or are too long for the comment that keeps them, and "" when
// they can be filed.
func (s *Kindling) checkResultDrafts(ctx context.Context, n int, role string, drafts []issue.Draft, limit int, kept []issue.Draft) (report string, err error) {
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
	if _, err := s.checkDrafts(ctx, n, drafts); err != nil {
		var r refusal
		if errors.As(err, &r) {
			return refused(r.Error()), nil
		}
		return "", err
	}
	if key, ok := reusedKey(drafts, kept); ok {
		return refused(fmt.Sprintf("draft %q reuses the key of a draft in force", key)), nil
	}
	d := issue.AttemptDrafts{Drafts: drafts}
	size := len(issue.RenderDrafts(role, d)) + len(issue.KeyMarker(issue.KindDrafts, issue.TimeKey(d.Started))) + len("\n\n\n")
	if size > issue.MaxCommentBody {
		return fmt.Sprintf("Your result's drafts are %d characters once recorded, and at most %d fit in the comment that keeps the drafts. Shorten the bodies or workflows, then end your turn with the result again.", size, issue.MaxCommentBody), nil
	}
	return "", nil
}

// fileMerged files the drafts of a merged pull request, then closes its issue,
// also when there is nothing to file. A design's drafts come from the design
// issue, which stays their source. On other issues, the author and review
// follow-ups are filed as one batch from the pull request. Each step finds its
// own earlier effect: fileDrafts finds the issues by key and the parents and
// links by reading GitHub, the closing comment is found by its marker, and a
// recorded completion ends filing for this merge.
func (s *Kindling) fileMerged(ctx context.Context, o observed, hold func(issue.Statement) error) error {
	n := o.issue.Number
	source, drafts := o.pr.Number, o.mergedDrafts()
	note, what := fmt.Sprintf("_Filed by kindling from #%d, the pull request for #%d._", source, n), "The pull request"
	if o.design() {
		source = n
		note, what = fmt.Sprintf("_Filed by kindling from the design of #%d._", n), "The design"
		// The designer drafts each task to a plan's standard.
		drafts = slices.Clone(drafts)
		for i := range drafts {
			drafts[i].NoPlan = true
		}
	}
	var hooks []filingHooks
	if slices.ContainsFunc(drafts, func(d issue.Draft) bool { return d.ReviewOrigin != nil }) {
		hooks = append(hooks, filingHooks{verify: func(stood []standing) error {
			return s.recordFiledReviewFollowUps(n, source, drafts, stood)
		}})
	}
	stood, err := s.fileDrafts(ctx, source, n, note, drafts, hooks...)
	var r refusal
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
		if err := s.store.edit(n, func(doc *issue.Document) {
			if doc.SpreadMerges == nil {
				doc.SpreadMerges = map[int]issue.SpreadMerge{}
			}
			merged := *o.spreadMerged
			merged.Cohorts = doc.SpreadMerges[o.pr.Number].Cohorts
			if len(o.spreadBindings) == 0 {
				doc.SpreadMerges[o.pr.Number] = merged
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
			doc.SpreadMerges[o.pr.Number] = merged
		}); err != nil {
			return err
		}
	}

	if len(o.unassignedDrafts) > 0 && !slices.ContainsFunc(o.ledger.Attempts, func(a issue.Attempt) bool {
		return a.Outcome == issue.OutcomeReleased && a.Head == o.pr.Head.SHA
	}) {
		var facts strings.Builder
		fmt.Fprintf(&facts, "No recorded author wrote the merged head %s. These drafts may still need filing:\n", issue.ShortSHA(o.pr.Head.SHA))
		for _, d := range o.unassignedDrafts {
			fmt.Fprintf(&facts, "\n- %s (key %s)", d.Title, d.Key)
		}
		return hold(fixedStatement(issue.CauseUnassignedDrafts, facts.String()))
	}

	var b strings.Builder
	if len(stood) == 0 {
		fmt.Fprintf(&b, "%s merged in #%d and creates no issues.", what, o.pr.Number)
	} else {
		fmt.Fprintf(&b, "%s merged in #%d, and kindling filed the issues it creates:\n\n", what, o.pr.Number)
	}
	for i, st := range stood {
		fmt.Fprintf(&b, "- #%d %s", st.Issue.Number, issue.Neutralise(issue.OneLine(st.Issue.Title, 200)))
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
	if err := s.publishClosing(ctx, n, b.String(), nil, &issue.Completion{PR: o.pr.Number}); err != nil {
		return err
	}
	s.log.Info("closing merged issue", "issue", n, "pr", o.pr.Number, "drafts", len(stood))
	return s.closeCompletedIssue(ctx, n)
}

// writeDrafts tells an attempt which drafts are in force and how its own
// relate to them: note says whether they replace these or join them. It writes
// nothing when none are in force.
func writeDrafts(b *strings.Builder, drafts []issue.Draft, note string) {
	if len(drafts) == 0 {
		return
	}
	text, _ := json.MarshalIndent(drafts, "", "  ")
	fmt.Fprintf(b, "\n## Drafts in force\n\n```json\n%s\n```\n\n%s\n", text, note)
}

// writeAuthorDrafts is writeDrafts for the drafts in force of o's author. The
// implementer's result names follow-ups by key, so it is shown them so.
func writeAuthorDrafts(b *strings.Builder, o observed, note string) {
	drafts := o.authorDrafts()
	if o.authorRole() != config.RoleImplementer {
		writeDrafts(b, drafts, note)
		return
	}
	writeFollowUps(b, "Follow-ups in force", drafts, note)
}

func writeFollowUps(b *strings.Builder, heading string, drafts []issue.Draft, note string) {
	if len(drafts) == 0 {
		return
	}
	text, _ := json.MarshalIndent(renderFollowUps(drafts), "", "  ")
	fmt.Fprintf(b, "\n## %s\n\n```json\n%s\n```\n\n%s\n", heading, text, note)
}

const (
	replaceDraftsNote = "Your result's drafts replace these whole. Return each one that still applies, with its key unchanged."
	// The implementer's result field is follow_ups.
	replaceFollowUpsNote = "Your result's follow_ups replace these whole. Return each one that still applies, with its key unchanged."

	addDraftsNote    = "Your result's drafts are added to these. Do not repeat one, and do not reuse its key. The set in force and your drafts together may not exceed limits.author_followups."
	reviewDraftsNote = "These are the author's follow-ups. Kindling files them when the pull request merges. Use them to recognise work already in force."
)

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
func reviewFollowUps(o observed) []issue.Draft {
	for i := len(o.reviews) - 1; i >= 0; i-- {
		r := o.reviews[i]
		if r.Head != o.pr.Head.SHA {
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
			sites := map[issue.Location]bool{f.Location: true}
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

// The filing verify hook runs while new issues are still reserved. Replaying
// the same source and key leaves the original revision and exclusion in place.
func (s *Kindling) recordFiledReviewFollowUps(home, source int, drafts []issue.Draft, stood []standing) error {
	doc, err := s.store.load(home)
	if err != nil {
		return err
	}
	for k, d := range drafts {
		if d.ReviewOrigin == nil {
			continue
		}
		st := stood[k]
		revision := reviewIssueRevision(st.Issue.Title, st.Issue.Body)
		r := issue.FiledReviewFollowUp{
			SourcePR: source, Key: d.FilingKey(), Origin: *d.ReviewOrigin, Revision: revision,
			Exclusion: d.ReviewOrigin.Exclusion,
		}
		filing := doc.ReviewFilings[source][r.Key]
		mark, markErr := s.originOf(st.Issue)
		switch {
		case st.Matched:
			r.Exclusion = "matched-issue"
			if filing.Origin.Equal(r.Origin) && filing.Matched == st.Issue.Number {
				r.Revision = filing.Revision
			}
		case markErr != nil || mark == nil || mark.For != source || mark.key() != r.Key || st.Issue.User.Login != s.self ||
			!filing.Origin.Equal(r.Origin) || filing.Matched != 0 || filing.Revision.Body == "":
			r.Exclusion = "unverified-creation"
		case revision != filing.Revision:
			r.Revision = filing.Revision
			r.Exclusion = "changed-revision"
		}
		if err := s.store.recordReviewFollowUp(st.Issue.Number, r); err != nil {
			return err
		}
	}
	return nil
}
