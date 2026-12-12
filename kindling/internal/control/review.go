package control

import "fmt"

const (
	severityBlocking = "blocking"
	severityNit      = "nit"

	// A follow-up finding does not block: it is worth an issue of its own, filed
	// when the pull request merges.
	severityFollowUp  = "follow-up"
	severityStructure = "structure"

	// The grounds a reviewer may give a blocking finding. A reviewer leaves a
	// nit's ground empty.
	groundDoneWhen   = "done_when"
	groundRegression = "regression"
	groundRule       = "rule"
)

// refusals enforces the configured follow-up limit.
func refusals(findings []Finding, limit int) []string {
	if n := len(followUpDrafts(findings)); n > limit {
		return []string{fmt.Sprintf("follow_ups: %d follow-ups; the limit is %d (limits.review_followups)", n, limit)}
	}
	return nil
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
