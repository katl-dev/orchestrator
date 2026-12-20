package github

import (
	"fmt"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review"
)

// QueuedReviewCheck reports that the head has been classified.
func QueuedReviewCheck(prefix, head string, risky bool) Check {
	return reviewCheck(prefix, head, risky, CheckState{
		Status: "queued", Title: "Review queued", Summary: "The head has been classified.",
	})
}

// ConcludedReviewCheck reports the verdict and links to the review in force.
func ConcludedReviewCheck(prefix, head string, risky bool, verdict review.Verdict, reviewURL string) (Check, error) {
	title, err := reviewVerdictTitle(verdict)
	if err != nil {
		return Check{}, err
	}
	if reviewURL == "" {
		return Check{}, fmt.Errorf("review verdict %q requires a review URL", verdict)
	}
	conclusion := "failure"
	if verdict == review.Approve {
		conclusion = "success"
	}
	return reviewCheck(prefix, head, risky, CheckState{
		Status:     "completed",
		Conclusion: conclusion,
		Title:      title,
		Summary:    fmt.Sprintf("[Review in force](%s)", reviewURL),
	}), nil
}

func reviewVerdictTitle(verdict review.Verdict) (string, error) {
	switch verdict {
	case review.Approve, review.Changes, review.Design:
		return "Review verdict: " + string(verdict), nil
	default:
		return "", fmt.Errorf("unknown review verdict %q", verdict)
	}
}

// NoReviewNeededCheck reports that the head's risk class requires no review.
func NoReviewNeededCheck(prefix, head string, risky bool) Check {
	return reviewCheck(prefix, head, risky, CheckState{
		Status: "completed", Conclusion: "neutral", Title: "No review needed",
		Summary: "This head does not require a review.",
	})
}

func reviewCheck(prefix, head string, risky bool, state CheckState) Check {
	state.Title += " (" + reviewRiskClass(risky) + ")"
	name := issues.ReviewCheckName(prefix)
	return Check{Head: head, Name: name, Key: head + "/" + name, CheckState: state}
}

func reviewRiskClass(risky bool) string {
	if risky {
		return "risky"
	}
	return "ordinary"
}
