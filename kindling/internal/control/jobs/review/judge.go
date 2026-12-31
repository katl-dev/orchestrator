package review

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// judgeReview decides the verdict and drafts from the checker's verified facts.
// The caller sets Head and Profile.
func judgeReview(result reviewerResult, checks []findingCheck, earlier *issue.Review, added, own map[string]map[int]bool, fileFollowUps bool, authorDrafts []issue.Draft) issue.Review {
	review := issue.Review{Summary: result.Summary}
	var dispositions []reviewpolicy.Disposition
	type group struct {
		first        int
		members      []draftFinding
		coveredSites []ledger.Location
	}
	var groups []group
	groupIndex := map[string]int{}
	coverage := map[int]int{} // finder number to draft group, or -1 for an author draft
	for i, f := range result.Findings {
		check := checks[i]
		body := f.Effect + "\n\n" + f.Evidence
		if !check.Holds {
			review.Refuted = append(review.Refuted, issue.RefutedFinding{Location: f.At, Body: body, Reason: check.Reason})
			continue
		}
		carries, _ := strconv.Atoi(answers.Deref(f.Carries)) // validated as null or an earlier finding number
		where := reviewpolicy.OnAddedLine
		if earlier != nil {
			switch {
			case added == nil || own == nil:
				where = reviewpolicy.DiffUnreadable
			case !added[f.At.Path][f.At.Line]:
				where = reviewpolicy.OffAddedLines
			case !own[f.At.Path][f.At.Line]:
				where = reviewpolicy.OutsideChange
			}
		}
		j := reviewpolicy.Judge(f.Facts, check.Check)
		if check.MovedFrom != nil && (where == reviewpolicy.OnAddedLine || where == reviewpolicy.OutsideChange && j.Verified.Origin != reviewpolicy.Main) {
			where = reviewpolicy.Relocated
		}
		carriesBlock := false
		if carries > 0 {
			prior := earlier.Findings[carries-1]
			carriesBlock = prior.Disposition == reviewpolicy.Block ||
				prior.Disposition == "" && prior.Severity == issue.SeverityBlocking
		}
		d := reviewpolicy.LaterRound(j.Decided, j.Verified.Origin, carriesBlock, where)
		dispositions = append(dispositions, d.Disposition)
		finding := issue.Finding{
			Location:            f.At,
			Number:              i + 1,
			Body:                body,
			Carries:             carries,
			Capped:              d.Capped,
			CappedOutsideChange: d.Capped && where == reviewpolicy.OutsideChange,
			Disposition:         d.Disposition,
			Verified: &issue.VerifiedFinding{
				Question:    j.Verified.Question,
				Origin:      j.Verified.Origin,
				Trigger:     j.Verified.Trigger,
				Consequence: j.Verified.Consequence,
				Title:       f.Title,
				DoneWhen:    f.DoneWhen,
			},
		}
		if d.Capped && where == reviewpolicy.Relocated {
			finding.CappedMovedFrom = check.MovedFrom
		}
		for _, site := range j.Verified.Elsewhere {
			finding.Verified.Elsewhere = append(finding.Verified.Elsewhere, ledger.Location{Path: site.Path(), Line: site.Line()})
		}
		switch d.Disposition {
		case reviewpolicy.Block:
			finding.Severity = issue.SeverityBlocking
			switch j.Verified.Question {
			case reviewpolicy.DoneWhen:
				finding.Ground = issue.GroundDoneWhen
			case reviewpolicy.Rule:
				finding.Ground = issue.GroundRule
			default:
				finding.Ground = issue.GroundRegression
			}
		case reviewpolicy.FollowUp, reviewpolicy.ArchitectureFollowUp:
			finding.Severity = issue.SeverityFollowUp
		case reviewpolicy.Nit:
			finding.Severity, finding.Edits = issue.SeverityNit, f.Edit
		case reviewpolicy.Structure:
			finding.Severity = issue.SeverityNit
		}
		if fileFollowUps && finding.Severity == issue.SeverityFollowUp {
			var at int
			finding.CoveredBy, at = duplicateCoverage(check.Duplicate, result.Findings, coverage)
			if finding.CoveredBy == "" {
				var found bool
				at, found = groupIndex[check.Group]
				if !found {
					at = len(groups)
					groups = append(groups, group{first: len(review.Findings)})
					if check.Group != "" {
						groupIndex[check.Group] = at
					}
				}
				member := draftFinding{number: i + 1, finding: f.templateFinding, elsewhere: finding.Verified.Elsewhere}
				groups[at].members = append(groups[at].members, member)
			} else if at >= 0 {
				groups[at].coveredSites = append(groups[at].coveredSites, f.At)
				groups[at].coveredSites = append(groups[at].coveredSites, finding.Verified.Elsewhere...)
			}
			coverage[i+1] = at
		}
		review.Findings = append(review.Findings, finding)
	}
	for _, group := range groups {
		d, evidence := findingDraft(group.members...)
		evidence.CoveredSites = group.coveredSites
		key := d.Key
		for suffix := 2; slices.ContainsFunc(authorDrafts, func(a issue.Draft) bool { return a.Key == d.Key }); suffix++ {
			d.Key = fmt.Sprintf("%s-%d", key, suffix)
		}
		review.Findings[group.first].Draft = &d
		review.Findings[group.first].DraftEvidence = &evidence
	}
	review.Verdict = string(reviewpolicy.VerdictOf(dispositions, result.OpenDecision))
	return review
}

// duplicateCoverage describes an earlier citation and returns the group that
// represents it, or -1 when there is no group.
// Validation has already checked that the citation is earlier or an author key.
func duplicateCoverage(duplicate string, findings []finderFinding, coverage map[int]int) (string, int) {
	if duplicate == "" {
		return "", -1
	}
	number, err := strconv.Atoi(duplicate)
	if err != nil {
		return fmt.Sprintf("author follow-up %q", duplicate), -1
	}
	if group, ok := coverage[number]; ok {
		return fmt.Sprintf("finding %d at %s in this review", number, issue.Located(findings[number-1].At)), group
	}
	return "", -1
}

type draftFinding struct {
	number    int
	finding   templateFinding
	elsewhere []ledger.Location
}

// findingDraft renders one issue for the findings that a single change fixes.
//
// Deliberate duplication: renderReviewDraft in controlplane/workitem/review_followups.go
// also renders grouped findings, and its planReviewFollowups mirrors judgeReview
// and duplicateCoverage. Kindling refuses an oversized draft, avoids author
// keys and sets KindlingChange. The control plane splits to fit the body cap
// and sets priority and defect. Join if Kindling needs to split groups or a
// third caller renders grouped findings.
//
// Deliberate duplication: TranslateFollowUps in kindling/internal/control/answers/answers.go
// preserves author-supplied draft text and metadata. This path builds the body
// from verified findings. Revisit if both sources need the same body layout
// or a third role produces drafts.
func findingDraft(members ...draftFinding) (issue.Draft, issue.ReviewDraftEvidence) {
	var criteria strings.Builder
	criteria.WriteString(issue.DoneWhenHeading)
	kindlingChange := false
	for _, member := range members {
		// Filing copies only the Done-when when a draft matches an open issue.
		sites := append([]ledger.Location{member.finding.At}, member.elsewhere...)
		fmt.Fprintf(&criteria, "\n- %s (Sites: %s)", strings.TrimSpace(member.finding.DoneWhen), issue.Locations(sites))
		kindlingChange = kindlingChange || answers.MentionsKindling(member.finding.Effect, member.finding.Evidence)
	}
	required := issue.Neutralise(criteria.String())
	var body strings.Builder
	// Share the remaining space across effects and evidence from every member.
	// The caller checks the result in case the sites and criteria alone overflow.
	budget := (issue.MaxDraftBody-len(required))/(2*len(members)) - len("> \n\n…")
	truncated := budget <= 0
	missing := false
	for _, member := range members {
		missing = missing || strings.TrimSpace(member.finding.DoneWhen) == ""
		for _, prose := range []string{member.finding.Effect, member.finding.Evidence} {
			missing = missing || strings.TrimSpace(prose) == ""
			if budget > 0 {
				quoted := strings.ReplaceAll(issue.Neutralise(prose), "\n", "\n> ")
				truncated = truncated || len(quoted) > budget
				fmt.Fprintf(&body, "> %s\n\n", issue.TruncateBytes(quoted, budget))
			}
		}
	}
	body.WriteString(required)
	first := members[0]
	d := issue.Draft{Key: fmt.Sprintf("review-finding-%d", first.number), Title: first.finding.Title, Body: body.String(), Kind: issue.DraftTask}
	d.KindlingChange = kindlingChange || answers.MentionsKindling(d.Title, required)
	evidence := issue.ReviewDraftEvidence{Members: len(members)}
	switch {
	case missing:
		evidence.Exclusion = "missing-finding-text"
	case truncated:
		evidence.Exclusion = "truncated-finding-text"
	}
	return d, evidence
}

// followUpDrafts returns the stored drafts in finding order. A grouped draft
// is stored once, with the first finding it covers.
//
// Deliberate duplication: followUpDrafts in control's reviewjob_test.go selects
// the same drafts. Join them if anything outside the job needs the selection.
func followUpDrafts(findings []issue.Finding) []issue.Draft {
	var drafts []issue.Draft
	for _, f := range findings {
		if f.FilesFollowUp() {
			drafts = append(drafts, *f.Draft)
		}
	}
	return drafts
}
