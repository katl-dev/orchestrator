package control

import "fmt"

const (
	severityBlocking = "blocking"
	severityNit      = "nit"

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
// be a blocking one of the earlier review. Nits are never refused.
func refusals(findings []Finding, earlier *Review) []string {
	var problems []string
	for i, f := range findings {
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
// is recorded as a nit. When that leaves no blocking finding the verdict is
// approve; otherwise the reviewer's verdict stands. added is nil when the diff
// could not be read, and then nothing is demoted. The caller sets Head and
// Profile.
func settle(result reviewerResult, earlier *Review, added map[string]map[int]bool) Review {
	review := Review{Verdict: result.Verdict, Summary: result.Summary, Findings: make([]Finding, len(result.Findings))}
	copy(review.Findings, result.Findings)

	demoted, blocking := 0, 0
	for i, f := range review.Findings {
		if f.Severity == severityBlocking && earlier != nil && added != nil && f.Carries == 0 && !added[f.Path][f.Line] {
			review.Findings[i].Severity, review.Findings[i].Demoted = severityNit, true
			demoted++
		}
		if review.Findings[i].Severity == severityBlocking {
			blocking++
		}
	}
	if demoted > 0 && blocking == 0 {
		review.Verdict = outcomeApprove
	}
	return review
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
