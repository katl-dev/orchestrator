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

// BranchIssue is the inverse of BranchName.
func BranchIssue(branch string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(branch, "kindling/issue-%d", &n); err != nil || BranchName(n) != branch {
		return 0, false
	}
	return n, true
}

// PRIssue identifies Kindling's work branches in the target repository.
func PRIssue(pr github.PR, repo string) (int, bool) {
	if !pr.HeadIn(repo) {
		return 0, false
	}
	return BranchIssue(pr.Head.Ref)
}

// OpenByIssue indexes the open delivery pull requests of repo by issue.
func OpenByIssue(prs []github.PR, repo string) map[int]*github.PR {
	byIssue := map[int]*github.PR{}
	for _, pr := range prs {
		if n, ok := PRIssue(pr, repo); ok {
			p := pr
			byIssue[n] = &p
		}
	}
	return byIssue
}
