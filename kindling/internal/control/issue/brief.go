package issue

import (
	"fmt"
	"strings"
)

// WriteConflict asks for the conflicts of pull request pr, replayed onto the
// default branch, to be resolved.
func WriteConflict(b *strings.Builder, pr int, conflicted []string) {
	fmt.Fprintf(b, `
# Task

Pull request #%d implements this issue, and the default branch has since
changed so that the pull request no longer applies. /work holds the default
branch with the pull request's whole change applied on top, uncommitted.
/launch/pr.patch is the pull request's change as it was written.

Resolve the conflicts so that the result keeps everything the default branch
changed and still does what the pull request intended.
`, pr)
	if len(conflicted) > 0 {
		b.WriteString("\nThese files hold conflict markers:\n\n")
		for _, f := range conflicted {
			fmt.Fprintf(b, "- %s\n", f)
		}
	}
}

// WriteCompletedPrerequisites names the closed prerequisites whose changes the
// checkout holds.
func WriteCompletedPrerequisites(b *strings.Builder, o Snapshot) {
	for _, p := range o.Prerequisites {
		if p.InHead {
			fmt.Fprintf(b, "\n#%d closed; its merged change (%s) is in /work. Read it before answering.\n", p.Issue, p.Commit)
		}
	}
}
