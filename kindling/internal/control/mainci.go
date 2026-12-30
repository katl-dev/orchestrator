package control

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	// mainCIKey prefixes the key of an issue filed for a red default branch. The
	// key ends with the short commit, so a closed issue stands for its own
	// commit only.
	mainCIKey = "main-ci-"

	logLines = 80
	logBytes = 8000
)

// watchDefaultBranch files a bug when a job of the default branch's head fails:
// the checks a pull request ran passed, so nothing else is looking at it. One
// issue stands for every failed job of the commit, since a failed job makes the
// jobs that summarise it fail too. While an issue it filed is open, a newer red
// commit files nothing: fixing that issue is the work, and the next red commit
// after it closes gets its own.
//
// A repeat is safe: the pass looks for the origin marker of an earlier issue
// for the commit first, and filing's origin marker is how the next pass finds
// this one.
func (s *Kindling) watchDefaultBranch(ctx context.Context) error {
	sha, err := s.gh.Head(ctx, s.defaultBranch)
	if err != nil {
		return err
	}
	s.mainSeen = sha
	if sha == s.mainHandled {
		return nil
	}
	runs, err := s.gh.Jobs(ctx, sha)
	if err != nil {
		return err
	}
	if state, failed := summariseCI(runs); state == issue.CIFailure {
		if err := s.fileDefaultBranchFailure(ctx, sha, failed); err != nil {
			return err
		}
		s.mainHandled = sha
	}
	return nil
}

func (s *Kindling) fileDefaultBranchFailure(ctx context.Context, sha string, failed []github.Job) error {
	filed, err := s.repositoryDrafts(ctx)
	if err != nil {
		return err
	}
	key := mainCIKey + sha[:7]
	for k, i := range filed {
		if k == key || strings.HasPrefix(k, mainCIKey) && i.State == "open" {
			return nil
		}
	}

	body := fmt.Sprintf("Checks fail on the default branch at %s, though the pull request that merged it passed them.\n\nFailed jobs:\n", sha[:7])
	for _, j := range failed {
		body += fmt.Sprintf("- [%s](%s)\n", j.Name, j.URL)
	}
	body += "\nFind the root cause and fix it. If the failure is not a defect in this repository, say what it is and file what would keep it from recurring.\n"
	if log, err := s.gh.JobLog(ctx, failed[0].ID); err == nil {
		body += fmt.Sprintf("\nEnd of the log of %s:\n\n```\n%s\n```\n", failed[0].Name, logTail(log))
	}
	body += fmt.Sprintf("\n%s the default branch's checks pass at a commit that has the fix, or this issue says why the failure was not a defect.", issue.DoneWhenHeading)

	_, err = s.filer.Create(ctx, 0, "_Filed by kindling from the default branch's checks._", issue.Draft{
		Key:    key,
		Title:  fmt.Sprintf("Fix %s failing on the default branch at %s", failed[0].Name, sha[:7]),
		Body:   body,
		Kind:   issue.DraftTask,
		Defect: issue.DefectFailsCheck,
	})
	return err
}

// repositoryDrafts finds issues filed for the repository as a whole.
func (s *Kindling) repositoryDrafts(ctx context.Context) (map[string]github.Issue, error) {
	all, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return nil, err
	}
	known := map[int]github.Issue{}
	for _, i := range all {
		if i.PullRequest == nil {
			known[i.Number] = i
		}
	}
	return s.filer.FiledFor(0, known), nil
}

// Deliberate duplication: commandLogTail in runner/delivery.go also bounds
// failure logs. Share the tailing code if both callers can use the same
// streaming input and size limits while rendering for their own audiences.
//
// logTail returns the end of a job log, cut at a line, without its control
// characters or anything that would close the code fence it is shown in.
func logTail(log string) string {
	log = strings.ToValidUTF8(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, log), "")
	lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
	tail := strings.Join(lines[max(0, len(lines)-logLines):], "\n")
	if len(tail) > logBytes {
		tail = tail[len(tail)-logBytes:]
		if _, rest, ok := strings.Cut(tail, "\n"); ok {
			tail = rest
		}
	}
	return strings.ReplaceAll(tail, "```", "'''")
}
