package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
)

// attemptDrafts holds the drafts of one author attempt, identified by Started.
type attemptDrafts struct {
	Started time.Time `json:"started"`
	Drafts  draftSet  `json:"drafts"`
}

// draftSet reads both current results and draft sets kept by older builds.
// Their one-based indexes belong to the original set, so dropping a retired
// task must also translate references before the set is joined or filed.
type draftSet []draft

type storedDraft struct {
	draft
	Retired bool `json:"accepts"`
}

// retiredDraftKeys reads the old identities for the filing-registration
// migration. Closure filings qualify their keys with the triage attempt.
func retiredDraftKeys(data []byte) (map[string]bool, map[string]bool, error) {
	type storedSet struct {
		Drafts []storedDraft `json:"drafts"`
	}
	var doc struct {
		Ledger             Ledger                     `json:"ledger"`
		Drafts             []displayRecord[storedSet] `json:"drafts"`
		ClosureAssessments []displayRecord[storedSet] `json:"closure_assessments"`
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
			if rec.Display.Marker != keyMarker(kindClosure, timeKey(a.Started)) {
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

func (ds *draftSet) UnmarshalJSON(data []byte) error {
	var stored []storedDraft
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	positions := make([]int, len(stored)+1)
	var surviving draftSet
	if stored != nil {
		surviving = make(draftSet, 0, len(stored))
	}
	for i, entry := range stored {
		if !entry.Retired {
			surviving = append(surviving, entry.draft)
			positions[i+1] = len(surviving)
		}
	}
	if len(surviving) != len(stored) {
		for i := range surviving {
			d := &surviving[i]
			if d.ParentDraft != 0 {
				if d.ParentDraft < 0 || d.ParentDraft >= len(positions) || positions[d.ParentDraft] == 0 {
					return fmt.Errorf("draft %q names a missing parent draft", d.Key)
				}
				d.ParentDraft = positions[d.ParentDraft]
			}
			after := d.After[:0]
			for _, p := range d.After {
				if p < 1 || p >= len(positions) {
					return fmt.Errorf("draft %q names a missing prerequisite draft", d.Key)
				}
				if positions[p] != 0 {
					after = append(after, positions[p])
				}
			}
			d.After = after
		}
	}
	*ds = surviving
	return nil
}

func renderDrafts(role string, d attemptDrafts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling drafts** from the %s attempt of %s. Kindling files the drafts of the merged change before closing this issue.\n\n", role, d.Started.UTC().Format("2006-01-02 15:04"))
	if len(d.Drafts) == 0 {
		b.WriteString("The attempt creates no issues.\n")
	}
	for i, dr := range d.Drafts {
		fmt.Fprintf(&b, "### %d. %s\n\n%s (key %s)\n\n", i+1,
			neutralise(dr.Title), neutralise(dr.Kind), neutralise(dr.Key))
		if dr.Workflow != nil {
			// Keep the workflow outside any Markdown fence the body leaves open.
			b.WriteString(dr.Workflow.Markdown())
		}
		fmt.Fprintf(&b, "%s\n\n", neutralise(dr.Body))
		if len(dr.Areas) != 0 {
			fmt.Fprintf(&b, "- Areas: %s\n", neutralise(strings.Join(dr.Areas, ", ")))
		}
		if dr.Parent != 0 {
			fmt.Fprintf(&b, "- Parent: #%d\n", dr.Parent)
		}
		if dr.ParentDraft != 0 {
			fmt.Fprintf(&b, "- Parent draft: %d\n", dr.ParentDraft)
		}
		if len(dr.After) != 0 {
			fmt.Fprintf(&b, "- After drafts: %v\n", dr.After)
		}
		if len(dr.BlockedBy) != 0 {
			fmt.Fprintf(&b, "- Blocked by issues: %v\n", dr.BlockedBy)
		}
		if len(dr.Blocks) != 0 {
			fmt.Fprintf(&b, "- Blocks issues: %v\n", dr.Blocks)
		}
		if dr.KindlingChange {
			b.WriteString("- Changes Kindling\n")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (d issueDocument) draftsFor(started time.Time) *attemptDrafts {
	for i := len(d.Drafts) - 1; i >= 0; i-- {
		if d.Drafts[i].Value.Started.Equal(started) {
			return &d.Drafts[i].Value
		}
	}
	return nil
}

func (d issueDocument) draftsInForce() *attemptDrafts {
	if a := d.Ledger.lastDesigned(); a != nil {
		return d.draftsFor(a.Started)
	}
	return nil
}

// Follow-ups are joined in ledger order. An attempt with no draft record
// contributes none.
func (d issueDocument) followUpsInForce() []draft {
	var sets [][]draft
	for _, a := range d.Ledger.followUpAttempts() {
		if found := d.draftsFor(a.Started); found != nil {
			sets = append(sets, found.Drafts)
		}
	}
	return joinDrafts(sets...)
}

// mergedAuthorDrafts selects the change that reached the merged source head.
func (d issueDocument) mergedAuthorDrafts(head, role string) (design *attemptDrafts, followUps, unassigned []draft) {
	author, rewrites := d.Ledger.authorship(head, role, true)
	if author == nil {
		if role == config.RoleDesigner {
			return nil, nil, nil
		}
		for _, a := range d.Ledger.afterCompletion() {
			if authored(a, role) || a.Role == config.RoleFixer {
				if found := d.draftsFor(a.Started); found != nil {
					unassigned = append(unassigned, found.Drafts...)
				}
			}
		}
		return nil, nil, unassigned
	}
	found := d.draftsFor(author.Started)
	if role == config.RoleDesigner {
		return found, nil, nil
	}
	var sets [][]draft
	if found != nil {
		sets = append(sets, found.Drafts)
	}
	for _, a := range rewrites {
		if a.Role == config.RoleFixer {
			if found := d.draftsFor(a.Started); found != nil {
				sets = append(sets, found.Drafts)
			}
		}
	}
	return nil, joinDrafts(sets...), nil
}

// joinDrafts concatenates sets of drafts into one batch. The indexes of a draft
// count within its own set, so each is shifted by the length of what precedes
// the set.
func joinDrafts(sets ...[]draft) []draft {
	var out []draft
	for _, set := range sets {
		shift := len(out)
		for _, d := range set {
			d.After = slices.Clone(d.After)
			for i := range d.After {
				d.After[i] += shift
			}
			if d.ParentDraft != 0 {
				d.ParentDraft += shift
			}
			out = append(out, d)
		}
	}
	return out
}

// checkResultDrafts returns what an author must correct before its turn ends: a
// report when the drafts are more than limit, cannot be filed, reuse the key of
// a draft in kept or are too long for the comment that keeps them, and "" when
// they can be filed.
func (s *Kindling) checkResultDrafts(ctx context.Context, n int, role string, drafts []draft, limit int, kept []draft) (report string, err error) {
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
	d := attemptDrafts{Drafts: drafts}
	size := len(renderDrafts(role, d)) + len(keyMarker(kindDrafts, timeKey(d.Started))) + len("\n\n\n")
	if size > maxCommentBody {
		return fmt.Sprintf("Your result's drafts are %d characters once recorded, and at most %d fit in the comment that keeps the drafts. Shorten the bodies or workflows, then end your turn with the result again.", size, maxCommentBody), nil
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
func (s *Kindling) fileMerged(ctx context.Context, o observed, hold func(Statement) error) error {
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
	if slices.ContainsFunc(drafts, func(d draft) bool { return d.reviewOrigin != nil }) {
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
		if err := s.store.edit(n, func(doc *issueDocument) {
			if doc.SpreadMerges == nil {
				doc.SpreadMerges = map[int]spreadMerge{}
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
				issue := binding.Issue
				if binding.DuplicateKey != "" {
					issue = doc.Filed[source][binding.DuplicateKey]
				}
				covered := issue > 0
				if issue == 0 {
					issue = doc.Filed[source][binding.Key]
				}
				if issue > 0 {
					doc.Filed[source][binding.Key] = issue
					doc.SpreadPaths[source][binding.Key] = binding.Paths
					if merged.Cohorts == nil {
						merged.Cohorts = map[string][]spread.HeadIdentity{}
					}
					merged.Cohorts[binding.Key] = binding.Cohort
					if covered {
						spreadCoverage = append(spreadCoverage, fmt.Sprintf("- Spread correction %s is covered by #%d.", binding.Key, issue))
					}
				}
			}
			doc.SpreadMerges[o.pr.Number] = merged
		}); err != nil {
			return err
		}
	}

	if len(o.unassignedDrafts) > 0 && !slices.ContainsFunc(o.ledger.Attempts, func(a Attempt) bool {
		return a.Outcome == outcomeReleased && a.Head == o.pr.Head.SHA
	}) {
		var facts strings.Builder
		fmt.Fprintf(&facts, "No recorded author wrote the merged head %s. These drafts may still need filing:\n", shortSHA(o.pr.Head.SHA))
		for _, d := range o.unassignedDrafts {
			fmt.Fprintf(&facts, "\n- %s (key %s)", d.Title, d.Key)
		}
		return hold(fixedStatement(causeUnassignedDrafts, facts.String()))
	}

	var b strings.Builder
	if len(stood) == 0 {
		fmt.Fprintf(&b, "%s merged in #%d and creates no issues.", what, o.pr.Number)
	} else {
		fmt.Fprintf(&b, "%s merged in #%d, and kindling filed the issues it creates:\n\n", what, o.pr.Number)
	}
	for i, st := range stood {
		fmt.Fprintf(&b, "- #%d %s", st.Issue.Number, neutralise(oneLine(st.Issue.Title, 200)))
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
	if err := s.publishClosing(ctx, n, b.String(), nil, &completion{PR: o.pr.Number}); err != nil {
		return err
	}
	s.log.Info("closing merged issue", "issue", n, "pr", o.pr.Number, "drafts", len(stood))
	return s.closeCompletedIssue(ctx, n)
}

// writeDrafts tells an attempt which drafts are in force and how its own
// relate to them: note says whether they replace these or join them. It writes
// nothing when none are in force.
func writeDrafts(b *strings.Builder, drafts []draft, note string) {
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

func writeFollowUps(b *strings.Builder, heading string, drafts []draft, note string) {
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
func reusedKey(drafts, kept []draft) (string, bool) {
	for _, d := range drafts {
		if slices.ContainsFunc(kept, func(k draft) bool { return k.Key == d.Key }) {
			return d.Key, true
		}
	}
	return "", false
}

// reviewFollowUps returns the drafts of the follow-up findings of the last
// review of the pull request's head, in finding order, and none when no review
// is of that head. An earlier head's review is not filed, because what it asked
// for may already be in the change.
func reviewFollowUps(o observed) []draft {
	for i := len(o.reviews) - 1; i >= 0; i-- {
		r := o.reviews[i]
		if r.Head != o.pr.Head.SHA {
			continue
		}
		var drafts []draft
		for j, f := range r.Findings {
			if !f.filesFollowUp() {
				continue
			}
			d := *f.Draft
			d.reviewOrigin = &reviewFollowUpOrigin{
				Head: r.Head, Round: i + 1, Finding: j + 1, At: f.Location,
				Exclusion: reviewFollowUpExclusion(r, f),
			}
			if f.DraftEvidence != nil {
				d.reviewOrigin.CoveredSites = f.DraftEvidence.CoveredSites
			}
			sites := map[Location]bool{f.Location: true}
			for _, site := range d.reviewOrigin.CoveredSites {
				sites[site] = true
			}
			if f.Verified != nil {
				for _, site := range f.Verified.Elsewhere {
					sites[site] = true
				}
			}
			d.reviewOrigin.AdditionalSites = len(sites) - 1
			drafts = append(drafts, d)
		}
		return drafts
	}
	return nil
}

func reviewFollowUpExclusion(r Review, f Finding) string {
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
func (s *Kindling) recordFiledReviewFollowUps(home, source int, drafts []draft, stood []standing) error {
	doc, err := s.store.load(home)
	if err != nil {
		return err
	}
	for k, d := range drafts {
		if d.reviewOrigin == nil {
			continue
		}
		st := stood[k]
		revision := reviewIssueRevision(st.Issue.Title, st.Issue.Body)
		r := filedReviewFollowUp{
			SourcePR: source, Key: d.originKey(), Origin: *d.reviewOrigin, Revision: revision,
			Exclusion: d.reviewOrigin.Exclusion,
		}
		filing := doc.ReviewFilings[source][r.Key]
		mark, markErr := s.originOf(st.Issue)
		switch {
		case st.Matched:
			r.Exclusion = "matched-issue"
			if filing.Origin.equal(r.Origin) && filing.Matched == st.Issue.Number {
				r.Revision = filing.Revision
			}
		case markErr != nil || mark == nil || mark.For != source || mark.key() != r.Key || st.Issue.User.Login != s.self ||
			!filing.Origin.equal(r.Origin) || filing.Matched != 0 || filing.Revision.Body == "":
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
