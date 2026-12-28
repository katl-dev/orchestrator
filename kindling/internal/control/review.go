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
		first        int
		members      []draftFinding
		coveredSites []Location
	}
	var groups []group
	groupIndex := map[string]int{}
	coverage := map[int]int{} // finder number to draft group, or -1 for an author draft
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
		for suffix := 2; slices.ContainsFunc(authorDrafts, func(a draft) bool { return a.Key == d.Key }); suffix++ {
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
		return fmt.Sprintf("finding %d at %s in this review", number, located(findings[number-1].At)), group
	}
	return "", -1
}

type draftFinding struct {
	number    int
	finding   templateFinding
	elsewhere []Location
}

// A missing DraftEvidence in a stored review means the filing text was
// rendered without a record of whether it retained the verified finding.
type reviewDraftEvidence struct {
	Members      int        `json:"members"`
	CoveredSites []Location `json:"covered_sites,omitempty"` // sites of duplicate findings represented by the draft
	Exclusion    string     `json:"exclusion,omitempty"`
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

func (f Finding) filesFollowUp() bool {
	return f.Severity == severityFollowUp && f.Draft != nil
}

// followUpDrafts returns the stored drafts in finding order. A grouped draft
// is stored once, with the first finding it covers.
func followUpDrafts(findings []Finding) []draft {
	var drafts []draft
	for _, f := range findings {
		if f.filesFollowUp() {
			drafts = append(drafts, *f.Draft)
		}
	}
	return drafts
}
