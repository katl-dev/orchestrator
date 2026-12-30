package mainci

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const interruptionKey = "merge-interrupted-"

// jobList writes what is known of interrupted jobs in at most limit bytes.
type jobList interface {
	WriteInterruptedJobs(ctx context.Context, b *strings.Builder, jobs []github.Job, limit int)
}

// Interruption returns the number of the issue that stands for an interrupted
// merge group of pr, filing one if there is none. The issue already filed for
// one of the jobs' runs stands for it, open or closed; otherwise the lowest
// open one for a job of the same name does. jobs must not be empty.
func Interruption(ctx context.Context, f filer, list jobList, pr int, group string, jobs []github.Job) (int, error) {
	filed, err := f.RepositoryDrafts(ctx)
	if err != nil {
		return 0, err
	}
	var key string
	prefixes := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		hash := sha256.Sum256([]byte(job.Name))
		prefix := fmt.Sprintf("%s%x-", interruptionKey, hash[:4])
		prefixes[prefix] = true
		exact := fmt.Sprintf("%s%d", prefix, job.ID)
		if ghIssue, ok := filed[exact]; ok {
			return ghIssue.Number, nil
		}
		if key == "" {
			key = exact
		}
	}
	var cause int
	for k, ghIssue := range filed {
		if end := strings.LastIndexByte(k, '-'); end >= 0 && prefixes[k[:end+1]] &&
			ghIssue.State == "open" && (cause == 0 || ghIssue.Number < cause) {
			cause = ghIssue.Number
		}
	}
	if cause != 0 {
		return cause, nil
	}

	var body strings.Builder
	fmt.Fprintf(&body, "The merge group for PR #%d was interrupted.\n", pr)
	if group != "" {
		fmt.Fprintf(&body, "\nGroup commit: `%s`.\n", group)
	}
	suffix := "\nFind the cause of the interruption and address it.\n\n" + issue.DoneWhenHeading + " The affected job completes in a merge group with the fix, or this issue documents why the interruption needs no repository change."
	limit := issue.MaxDraftBody - len(issue.Neutralise(body.String())) - len(issue.Neutralise(suffix))
	list.WriteInterruptedJobs(ctx, &body, jobs, limit)
	body.WriteString(suffix)
	// The origin key makes a repeat after a lost create response find the
	// existing issue, including one that has already been closed.
	ghIssue, err := f.Create(ctx, 0, "_Filed by kindling from a merge group. See the merge controller in docs/design/control-plane.md._", issue.Draft{
		Key:    key,
		Title:  fmt.Sprintf("Investigate %s interruption in the merge queue", jobs[0].Name),
		Body:   body.String(),
		Kind:   issue.DraftTask,
		Defect: issue.DefectMerged,
	})
	return ghIssue.Number, err
}
