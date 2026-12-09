package control

import "fmt"

const (
	severityBlocking = "blocking"
	severityNit      = "nit"

	// A follow-up finding does not block: it is worth an issue of its own, filed
	// when the pull request merges.
	severityFollowUp  = "follow-up"
	severityStructure = "structure"

	// The grounds on which a finding may block. A nit's ground is "none".
	groundDoneWhen   = "done_when"
	groundRegression = "regression"
	groundRule       = "rule"
)

func validGround(g string) bool {
	return g == groundDoneWhen || g == groundRegression || g == groundRule
}

// refusals lists what makes a reviewer's findings unusable, each by its path in
// the result. A blocking finding must name a ground, and a carried finding must
// be a blocking one of the earlier review. A review may carry at most limit
// follow-ups. Nits are never refused.
// Deliberate duplication: join with roles.reviewerProblems and its template
// checks when kindling loads its reviewer from roles/ (#214).
func refusals(findings []Finding, earlier *Review, limit int) []string {
	var problems []string
	if n := len(followUpDrafts(findings)); n > limit {
		problems = append(problems, fmt.Sprintf("findings: %d follow-up findings; the limit is %d (limits.review_followups)", n, limit))
	}
	for i, f := range findings {
		if f.Severity == severityFollowUp && f.Draft == nil {
			problems = append(problems, fmt.Sprintf("findings[%d].draft: a follow-up finding carries the draft of its issue", i))
		}
		if f.Severity != severityBlocking {
			continue
		}
		if !validGround(f.Ground) {
			problems = append(problems, fmt.Sprintf("findings[%d].ground: %q is not done_when, regression or rule; a blocking finding names the ground on which it blocks, or is a nit", i, f.Ground))
		}
		switch {
		case f.Carries == 0:
		case earlier == nil:
			problems = append(problems, fmt.Sprintf("findings[%d].carries: is %d, but there is no earlier review; use 0", i, f.Carries))
		case f.Carries < 0 || f.Carries > len(earlier.Findings):
			problems = append(problems, fmt.Sprintf("findings[%d].carries: is %d, but the earlier review has %d findings", i, f.Carries, len(earlier.Findings)))
		case earlier.Findings[f.Carries-1].Severity != severityBlocking:
			problems = append(problems, fmt.Sprintf("findings[%d].carries: finding [%d] of the earlier review was not blocking", i, f.Carries))
		}
	}
	return problems
}

// settle applies the later-round rule to a result. A blocking finding that
// carries no earlier finding and lies on no line added since the earlier review
// is recorded as a nit. A follow-up is never demoted, and a draft is kept only
// on a follow-up. When no blocking finding remains and the result had a
// follow-up, structural finding or demotion the verdict is approve; otherwise the reviewer's
// verdict stands. added is nil when the diff
// could not be read, and then nothing is demoted. The caller sets Head and
// Profile.
func settle(result reviewerResult, earlier *Review, added map[string]map[int]bool) Review {
	review := Review{Verdict: result.Verdict, Summary: result.Summary, Findings: make([]Finding, len(result.Findings))}
	copy(review.Findings, result.Findings)

	demoted, blocking, nonBlocking := 0, 0, 0
	for i, f := range review.Findings {
		if f.Severity == severityFollowUp {
			nonBlocking++
		} else {
			review.Findings[i].Draft = nil
			if f.Severity == severityStructure {
				nonBlocking++
			}
		}
		if f.Severity == severityBlocking && earlier != nil && added != nil && f.Carries == 0 && !added[f.Path][f.Line] {
			review.Findings[i].Severity, review.Findings[i].Demoted = severityNit, true
			demoted++
		}
		if review.Findings[i].Severity == severityBlocking {
			blocking++
		}
	}
	if (demoted > 0 || nonBlocking > 0) && blocking == 0 {
		review.Verdict = outcomeApprove
	}
	return review
}

// followUpDrafts returns the drafts of the follow-up findings, in order.
func followUpDrafts(findings []Finding) []draft {
	var drafts []draft
	for _, f := range findings {
		if f.Severity == severityFollowUp && f.Draft != nil {
			drafts = append(drafts, *f.Draft)
		}
	}
	return drafts
}

func countDemoted(findings []Finding) int {
	n := 0
	for _, f := range findings {
		if f.Demoted {
			n++
		}
	}
	return n
}

func countStructure(reviews []Review) int {
	count := 0
	for _, review := range reviews {
		for _, f := range review.Findings {
			if f.Severity == severityStructure {
				count++
			}
		}
	}
	return count
}
