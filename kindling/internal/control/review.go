package control

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

func (r Review) matchesRequirement(l Ledger) bool {
	_, revision := l.requirementDirection()
	return r.RequirementRevision.Equal(revision)
}

const checkerFailedDetail = "checker failed"

const (
	severityBlocking = "blocking"
	severityNit      = "nit"
	severityFollowUp = "follow-up"

	// The grounds Kindling records for blocking findings.
	groundDoneWhen   = "done_when"
	groundRegression = "regression"
	groundRule       = "rule"
)

// judgeReview decides the verdict and drafts from the checker's verified facts.
// The caller sets Head and Profile.
func judgeReview(result reviewerResult, checks []findingCheck, earlier *Review, added map[string]map[int]bool, fileFollowUps bool, authorDrafts []draft) Review {
	review := Review{Summary: result.Summary}
	var dispositions []reviewpolicy.Disposition
	type group struct {
		first   int
		members []draftFinding
	}
	var groups []group
	groupIndex := map[string]int{}
	covered := make([]bool, len(result.Findings))
	for i, f := range result.Findings {
		check := checks[i]
		body := f.Effect + "\n\n" + f.Evidence
		if !check.Holds {
			review.Refuted = append(review.Refuted, refutedFinding{Location: f.At, Body: body, Reason: check.Reason})
			continue
		}
		carries, _ := strconv.Atoi(deref(f.Carries)) // validated as null or an earlier finding number
		where := reviewpolicy.OnAddedLine
		if earlier != nil {
			switch {
			case added == nil:
				where = reviewpolicy.DiffUnreadable
			case !added[f.At.Path][f.At.Line]:
				where = reviewpolicy.OffAddedLines
			}
		}
		j := reviewpolicy.Judge(f.Facts, check.Check)
		carriesBlock := false
		if carries > 0 {
			prior := earlier.Findings[carries-1]
			carriesBlock = prior.Disposition == reviewpolicy.Block ||
				prior.Disposition == "" && prior.Severity == severityBlocking
		}
		d := reviewpolicy.LaterRound(j.Decided, carriesBlock, where)
		dispositions = append(dispositions, d.Disposition)
		finding := Finding{
			Location: f.At, Body: body, Carries: carries, Capped: d.Capped, Disposition: d.Disposition,
			Verified: &verifiedFinding{
				Question: j.Verified.Question, Origin: j.Verified.Origin, Trigger: j.Verified.Trigger,
				Consequence: j.Verified.Consequence, Title: f.Title, DoneWhen: f.DoneWhen,
			},
		}
		for _, site := range j.Verified.Elsewhere {
			finding.Verified.Elsewhere = append(finding.Verified.Elsewhere, Location{Path: site.Path(), Line: site.Line()})
		}
		switch d.Disposition {
		case reviewpolicy.Block:
			finding.Severity = severityBlocking
			switch j.Verified.Question {
			case reviewpolicy.DoneWhen:
				finding.Ground = groundDoneWhen
			case reviewpolicy.Rule:
				finding.Ground = groundRule
			default:
				finding.Ground = groundRegression
			}
		case reviewpolicy.FollowUp, reviewpolicy.ArchitectureFollowUp:
			finding.Severity = severityFollowUp
		case reviewpolicy.Nit:
			finding.Severity, finding.Edits = severityNit, f.Edit
		case reviewpolicy.Structure:
			finding.Severity = severityNit
		}
		if fileFollowUps && finding.Severity == severityFollowUp {
			finding.CoveredBy = duplicateCoverage(check.Duplicate, result.Findings, covered)
			if finding.CoveredBy == "" {
				at, found := groupIndex[check.Group]
				if !found {
					at = len(groups)
					groups = append(groups, group{first: len(review.Findings)})
					if check.Group != "" {
						groupIndex[check.Group] = at
					}
				}
				member := draftFinding{number: i + 1, finding: f.templateFinding, elsewhere: finding.Verified.Elsewhere}
				groups[at].members = append(groups[at].members, member)
			}
			covered[i] = true
		}
		review.Findings = append(review.Findings, finding)
	}
	for _, group := range groups {
		d, evidence := findingDraft(group.members...)
		key := d.Key
		for suffix := 2; slices.ContainsFunc(authorDrafts, func(a draft) bool { return a.Key == d.Key }); suffix++ {
			d.Key = fmt.Sprintf("%s-%d", key, suffix)
		}
		review.Findings[group.first].Draft = &d
		review.Findings[group.first].DraftEvidence = &evidence
	}
	review.Verdict = string(reviewpolicy.VerdictOf(dispositions, result.OpenDecision))
	return review
}

// duplicateCoverage names the other draft only if it will represent the work.
// Validation has already checked that the citation is earlier or an author key.
func duplicateCoverage(duplicate string, findings []finderFinding, covered []bool) string {
	if duplicate == "" {
		return ""
	}
	number, err := strconv.Atoi(duplicate)
	if err != nil {
		return fmt.Sprintf("author follow-up %q", duplicate)
	}
	if covered[number-1] {
		return fmt.Sprintf("finding %d at %s in this review", number, located(findings[number-1].At))
	}
	return ""
}

type draftFinding struct {
	number    int
	finding   templateFinding
	elsewhere []Location
}

// A missing DraftEvidence in a stored review means the filing text was
// rendered without a record of whether it retained the verified finding.
type reviewDraftEvidence struct {
	Members   int    `json:"members"`
	Exclusion string `json:"exclusion,omitempty"`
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
// Deliberate duplication: translateFollowUps in kindling/internal/control/template.go
// preserves author-supplied draft text and metadata. This path builds the body
// from verified findings. Revisit if both sources need the same body layout
// or a third role produces drafts.
func findingDraft(members ...draftFinding) (draft, reviewDraftEvidence) {
	var criteria strings.Builder
	criteria.WriteString(doneWhenHeading)
	kindlingChange := false
	for _, member := range members {
		// Filing copies only the Done-when when a draft matches an open issue.
		sites := append([]Location{member.finding.At}, member.elsewhere...)
		fmt.Fprintf(&criteria, "\n- %s (Sites: %s)", strings.TrimSpace(member.finding.DoneWhen), locations(sites))
		kindlingChange = kindlingChange || mentionsKindling(member.finding.Effect, member.finding.Evidence)
	}
	required := neutralise(criteria.String())
	var body strings.Builder
	// Share the remaining space across effects and evidence from every member.
	// The caller checks the result in case the sites and criteria alone overflow.
	budget := (maxDraftBody-len(required))/(2*len(members)) - len("> \n\n…")
	truncated := budget <= 0
	missing := false
	for _, member := range members {
		missing = missing || strings.TrimSpace(member.finding.DoneWhen) == ""
		for _, prose := range []string{member.finding.Effect, member.finding.Evidence} {
			missing = missing || strings.TrimSpace(prose) == ""
			if budget > 0 {
				quoted := strings.ReplaceAll(neutralise(prose), "\n", "\n> ")
				truncated = truncated || len(quoted) > budget
				fmt.Fprintf(&body, "> %s\n\n", truncateBytes(quoted, budget))
			}
		}
	}
	body.WriteString(required)
	first := members[0]
	d := draft{Key: fmt.Sprintf("review-finding-%d", first.number), Title: first.finding.Title, Body: body.String(), Kind: draftTask}
	d.KindlingChange = kindlingChange || mentionsKindling(d.Title, required)
	evidence := reviewDraftEvidence{Members: len(members)}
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
func followUpDrafts(findings []Finding) []draft {
	var drafts []draft
	for _, f := range findings {
		if f.Severity == severityFollowUp && f.Draft != nil {
			drafts = append(drafts, *f.Draft)
		}
	}
	return drafts
}
