package control

import (
	"fmt"
	"strconv"
	"strings"

	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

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
func judgeReview(result reviewerResult, checks []findingCheck, laterRound bool, added map[string]map[int]bool, fileFollowUps bool) Review {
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
		if laterRound {
			switch {
			case added == nil:
				where = reviewpolicy.DiffUnreadable
			case !added[f.At.Path][f.At.Line]:
				where = reviewpolicy.OffAddedLines
			}
		}
		j := reviewpolicy.Judge(f.Facts, check.Check)
		d := reviewpolicy.LaterRound(j.Decided, carries > 0, where)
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
		case reviewpolicy.Nit, reviewpolicy.Structure:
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
		d := findingDraft(group.members...)
		review.Findings[group.first].Draft = &d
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

// findingDraft renders one issue for the findings that a single change fixes.
//
// Deliberate duplication: translateFollowUps in kindling/internal/control/template.go
// preserves author-supplied draft text and metadata. This path builds the body
// from verified findings. Revisit if both sources need the same body layout
// or a third role produces drafts.
func findingDraft(members ...draftFinding) draft {
	var body strings.Builder
	for _, member := range members {
		f := member.finding
		prose := f.Effect + "\n\n" + f.Evidence
		fmt.Fprintf(&body, "> %s\n\n", strings.ReplaceAll(prose, "\n", "\n> "))
		fmt.Fprintf(&body, "- %s:%d\n", f.At.Path, f.At.Line)
		for _, site := range member.elsewhere {
			fmt.Fprintf(&body, "- %s:%d\n", site.Path, site.Line)
		}
		body.WriteByte('\n')
	}
	body.WriteString(doneWhenHeading)
	for _, member := range members {
		fmt.Fprintf(&body, "\n- %s", strings.TrimSpace(member.finding.DoneWhen))
	}
	first := members[0]
	d := draft{Key: fmt.Sprintf("review-finding-%d", first.number), Title: first.finding.Title, Body: body.String(), Kind: draftTask}
	d.KindlingChange = mentionsKindling(d.Title, d.Body)
	return d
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
