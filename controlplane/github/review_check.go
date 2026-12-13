package github

import (
	"fmt"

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
	var conclusion string
	switch verdict {
	case review.Approve:
		conclusion = "success"
	case review.Changes, review.Design:
		conclusion = "failure"
	default:
		return Check{}, fmt.Errorf("unknown review verdict %q", verdict)
	}
	if reviewURL == "" {
		return Check{}, fmt.Errorf("review verdict %q requires a review URL", verdict)
	}
	return reviewCheck(prefix, head, risky, CheckState{
		Status:     "completed",
		Conclusion: conclusion,
		Title:      "Review verdict: " + string(verdict),
		Summary:    fmt.Sprintf("[Review in force](%s)", reviewURL),
	}), nil
}

// NoReviewNeededCheck reports that the head's risk class requires no review.
func NoReviewNeededCheck(prefix, head string, risky bool) Check {
	return reviewCheck(prefix, head, risky, CheckState{
		Status: "completed", Conclusion: "neutral", Title: "No review needed",
		Summary: "This head does not require a review.",
	})
}

func reviewCheck(prefix, head string, risky bool, state CheckState) Check {
	class := "ordinary"
	if risky {
		class = "risky"
	}
	state.Title += " (" + class + ")"
	name := prefix + "/review"
	return Check{Head: head, Name: name, Key: head + "/" + name, CheckState: state}
}
