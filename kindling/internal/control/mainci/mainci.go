// Package mainci owns the CI failures kindling files as issues: a job of the
// default branch's head that fails, for which it also reports that the head
// moved, and an interrupted merge group, with the key that finds each again.
// When to look, and what follows a filing or a move, are its callers'. It
// imports issue, leaf packages and the GitHub types, and never control or a job
// package.
package mainci

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	// mainCIKey prefixes the key of an issue filed for a red default branch. The
	// key ends with the short commit, so a closed issue stands for its own
	// commit only.
	mainCIKey = "main-ci-"
)

// hub is what the watcher reads on GitHub.
type hub interface {
	Head(ctx context.Context, branch string) (string, error)
	Jobs(ctx context.Context, sha string) ([]github.Job, error)
	JobLog(ctx context.Context, id int64) (string, error)
}

// filer finds and opens the issues filed for the repository as a whole.
type filer interface {
	RepositoryDrafts(ctx context.Context) (map[string]github.Issue, error)
	Create(ctx context.Context, source int, note string, d issue.Draft) (github.Issue, error)
}

// Watcher remembers the head it last read. It is not safe for concurrent use.
type Watcher struct {
	gh     hub
	filer  filer
	branch func() string // the default branch, read at each use
	// handled is the head whose failure has an issue.
	handled string
	seen    string
}

func New(gh hub, filer filer, branch func() string) *Watcher {
	return &Watcher{gh: gh, filer: filer, branch: branch}
}

// Watch files a bug when a job of the default branch's head fails: the checks a
// the checks a pull request ran passed, so nothing else is looking at it. One
// issue stands for every failed job of the commit, since a failed job makes the
// jobs that summarise it fail too. While an issue it filed is open, a newer red
// commit files nothing: fixing that issue is the work, and the next red commit
// after it closes gets its own.
//
// A repeat is safe: the pass looks for the origin marker of an earlier issue
// for the commit first, and filing's origin marker is how the next pass finds
// this one.
func (w *Watcher) Watch(ctx context.Context) error {
	sha, err := w.gh.Head(ctx, w.branch())
	if err != nil {
		return err
	}
	w.seen = sha
	if sha == w.handled {
		return nil
	}
	runs, err := w.gh.Jobs(ctx, sha)
	if err != nil {
		return err
	}
	if state, failed := issue.SummariseCI(runs); state == issue.CIFailure {
		if err := w.file(ctx, sha, failed); err != nil {
			return err
		}
		w.handled = sha
	}
	return nil
}

// Moved reports whether the default branch's head differs from the one last
// read, by it or by Watch: a pull request has landed, whoever merged it. A
// failed read reports no move.
func (w *Watcher) Moved(ctx context.Context) bool {
	sha, err := w.gh.Head(ctx, w.branch())
	if err != nil {
		return false
	}
	moved := w.seen != "" && sha != w.seen
	w.seen = sha
	return moved
}

func (w *Watcher) file(ctx context.Context, sha string, failed []github.Job) error {
	filed, err := w.filer.RepositoryDrafts(ctx)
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
	if log, err := w.gh.JobLog(ctx, failed[0].ID); err == nil {
		body += fmt.Sprintf("\nEnd of the log of %s:\n\n```\n%s\n```\n", failed[0].Name, issue.LogTail(log))
	}
	body += fmt.Sprintf("\n%s the default branch's checks pass at a commit that has the fix, or this issue says why the failure was not a defect.", issue.DoneWhenHeading)

	_, err = w.filer.Create(ctx, 0, "_Filed by kindling from the default branch's checks._", issue.Draft{
		Key:    key,
		Title:  fmt.Sprintf("Fix %s failing on the default branch at %s", failed[0].Name, sha[:7]),
		Body:   body,
		Kind:   issue.DraftTask,
		Defect: issue.DefectFailsCheck,
	})
	return err
}
