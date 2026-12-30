package issue

import (
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// LabelActionNeeded is the one terminal state: kindling adds it and only the
// maintainer removes it.
const LabelActionNeeded = "kindling/action-needed"

// Held reports whether the issue or its open pull request carries the label that
// only the maintainer removes.
func Held(ghIssue github.Issue, pr *github.PR) bool {
	return ghIssue.HasLabel(LabelActionNeeded) ||
		pr != nil && pr.State == "open" && !pr.Merged && pr.HasLabel(LabelActionNeeded)
}

// BranchName is the branch kindling works an issue on.
func BranchName(n int) string { return fmt.Sprintf("kindling/issue-%d", n) }
