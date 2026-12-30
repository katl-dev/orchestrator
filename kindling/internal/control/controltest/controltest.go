// Package controltest puts in place what a part of kindling below the loop
// finds when it runs: the fake tracker, and the records and pull request that
// earlier work left in it and in the store.
package controltest

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// NewGitHub starts a tracker for repository o/r holding st, and a client of it.
// It guards the maintainer's label.
func NewGitHub(t *testing.T, st *githubtest.State) (githubtest.GitHub, *github.Client) {
	t.Helper()
	if st.Comments == nil {
		st.Comments = map[int][]github.Comment{}
	}
	g := githubtest.GitHub{File: filepath.Join(t.TempDir(), "state.json")}
	st.Save(g.File)
	gh, err := github.New("o/r", githubtest.App(t), g, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	GuardActionNeeded(t, g)
	return g, gh
}

// GuardActionNeeded fails t at its end if kindling removed the maintainer's
// label, whatever the test did.
func GuardActionNeeded(t *testing.T, g githubtest.GitHub) {
	t.Helper()
	t.Cleanup(func() {
		for _, w := range g.State().Writes {
			request, _ := url.PathUnescape(w)
			if strings.HasPrefix(request, "DELETE ") && strings.HasSuffix(request, "/labels/"+issue.LabelActionNeeded) {
				t.Errorf("kindling removed %s: %s", issue.LabelActionNeeded, w)
			}
		}
	})
}

// OpenStore creates the store of repository o/r in dir, if there is none, and
// opens it until the test ends. To stand in for a new process, close it and
// call OpenStore again.
func OpenStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	st := store.New(dir)
	if _, _, err := st.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// RestartStore closes st and starts it again as kindling does at startup.
func RestartStore(t *testing.T, st *store.Store, repo string, log *slog.Logger) {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	lock, _, err := st.Start(repo, log)
	if err != nil {
		t.Fatal(err)
	}
	ReleaseStoreLock(t, lock)
}

// ReleaseStoreLock releases the lock store.Start returned.
func ReleaseStoreLock(t *testing.T, lock *os.File) {
	t.Helper()
	defer func() { _ = lock.Close() }()
	// A child forked by a parallel test can inherit the descriptor until exec.
	// Release this store's lock before another open can race that exec.
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
}

// Load returns the record of issue n.
func Load(t *testing.T, st *store.Store, n int) issue.Document {
	t.Helper()
	d, err := st.Load(n)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Edit changes the record of issue n.
func Edit(t *testing.T, st *store.Store, n int, edit func(*issue.Document)) {
	t.Helper()
	if err := st.Edit(n, edit); err != nil {
		t.Fatal(err)
	}
}

// Record replaces the attempts in the ledger of issue n.
func Record(t *testing.T, st *store.Store, n int, attempts ...ledger.Attempt) {
	t.Helper()
	Edit(t, st, n, func(d *issue.Document) { d.Ledger.Attempts = attempts })
}

// PostDrafts records the drafts of the attempt on issue n that started then,
// and the comment showing them.
func PostDrafts(t *testing.T, st *store.Store, g githubtest.GitHub, n int, started time.Time, drafts ...issue.Draft) {
	t.Helper()
	value := issue.AttemptDrafts{Started: started, Drafts: drafts}
	shown := issue.Display{Destination: n, Marker: issue.KeyMarker(issue.KindDrafts, ledger.TimeKey(started)), Body: issue.RenderDrafts(config.RoleDesigner, value)}
	g.Edit(func(s *githubtest.State) { shown.SetAddress(s.AddComment(n, "me", shown.Text())) })
	Edit(t, st, n, func(d *issue.Document) {
		d.Drafts = append(d.Drafts, issue.DisplayRecord[issue.AttemptDrafts]{Value: value, Display: shown})
	})
}

// PostReview records an approval of head on issue 7's pull request 70, with the
// comment showing it.
func PostReview(t *testing.T, st *store.Store, g githubtest.GitHub, head string, findings ...issue.Finding) {
	t.Helper()
	SeedReview(t, st, g, issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "codex/sol/medium", Findings: findings})
}

// SeedReview records a review on issue 7's pull request 70, with the comment
// showing it.
func SeedReview(t *testing.T, st *store.Store, g githubtest.GitHub, review issue.Review) {
	t.Helper()
	shown := issue.Display{Destination: 70, Marker: issue.KeyMarker(issue.KindReview, fmt.Sprintf("seed-%d", len(Reviews(t, st)))), Body: issue.RenderReview(review)}
	g.Edit(func(s *githubtest.State) { shown.SetAddress(s.AddComment(70, "me", shown.Text())) })
	Edit(t, st, 7, func(d *issue.Document) {
		d.EditPR(70, func(p *issue.PullRequestRecords) {
			p.Reviews = append(p.Reviews, issue.DisplayRecord[issue.Review]{Value: review, Display: shown})
		})
	})
}

// Reviews returns the reviews recorded for issue 7's pull request 70.
func Reviews(t *testing.T, st *store.Store) []issue.Review {
	t.Helper()
	var reviews []issue.Review
	for _, r := range Load(t, st, 7).PullRequests[70].Reviews {
		reviews = append(reviews, r.Value)
	}
	return reviews
}

// ClearReviews forgets the records and comments of pull request 70.
func ClearReviews(t *testing.T, st *store.Store, g githubtest.GitHub) {
	t.Helper()
	Edit(t, st, 7, func(d *issue.Document) { delete(d.PullRequests, 70) })
	g.Edit(func(s *githubtest.State) { delete(s.Comments, 70) })
}

// OpenPR gives issue 7 a draft pull request whose head is the default branch's.
func OpenPR(repo *gitwstest.Repo, g githubtest.GitHub) {
	head := repo.Run(repo.Origin, "rev-parse", "main")
	g.Edit(func(s *githubtest.State) {
		s.PR = githubtest.OpenPR(head, true)
		s.PR.Head.Ref = issue.BranchName(7)
	})
}

// ApprovedPR gives issue 7 an open, approved and green pull request whose head,
// which it returns, changes the default branch as edit does. The attempts that
// led there are the caller's to Record.
func ApprovedPR(t *testing.T, repo *gitwstest.Repo, st *store.Store, g githubtest.GitHub, edit func(dir string)) string {
	t.Helper()
	repo.Commit("main", map[string]string{"kindling/main.go": "package main\n\nfunc main() {}\n"}, "kindling")
	repo.Run(repo.Origin, "checkout", "-q", "-b", issue.BranchName(7))
	edit(repo.Origin)
	repo.Run(repo.Origin, "add", "-A")
	repo.Run(repo.Origin, "commit", "-q", "-m", "change")
	head := repo.Run(repo.Origin, "rev-parse", "HEAD")
	repo.Run(repo.Origin, "checkout", "-q", "main")

	g.Edit(func(s *githubtest.State) {
		s.PR = githubtest.OpenPR(head, true)
		s.PR.Head.Ref = issue.BranchName(7)
		s.Message = "Change it\n\nKindling-Refs: #7\n"
	})
	PostReview(t, st, g, head)
	return head
}

// AddEpic adds an open epic numbered n that matches no draft.
func AddEpic(g githubtest.GitHub, n int) {
	g.Add(github.Issue{Number: n, Title: fmt.Sprintf("Epic %d about unrelated things", n), Body: fmt.Sprintf("Group of work number %d", n), Type: &github.IssueType{Name: issue.TypeEpic}})
}

// SubIssues makes issue 7 an epic of kindling's with the given sub-issues.
func SubIssues(g githubtest.GitHub, subs ...github.Issue) {
	g.Edit(func(s *githubtest.State) {
		s.Issue.Type = &github.IssueType{Name: issue.TypeEpic}
		s.Issue.User.Login = "me"
		s.SubIssues = map[int][]github.Issue{7: subs}
	})
}

// MergedSource merges issue 7's pull request at head h1, with the issue under
// epic 40. The attempts that led there are the caller's to Record.
func MergedSource(g githubtest.GitHub) {
	AddEpic(g, 40)
	g.Edit(func(s *githubtest.State) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), "h1"
		s.PR, s.Parent = pr, 40
	})
}

// CloseBeforeFiling closes issue 7, one of kindling's, as completed, with epic
// 40 to file under.
func CloseBeforeFiling(g githubtest.GitHub) {
	g.Edit(func(s *githubtest.State) {
		s.SetIssueState(7, "closed", "completed")
		s.Issue.User.Login = "me"
		s.ListGraph = true
		s.Update(40, func(i *github.Issue) {
			i.Labels = []github.Label{{Name: issue.LabelEpic}}
		})
	})
}

// AddMarker posts a marker of the kind holding value on issue n as author,
// after text.
func AddMarker(t *testing.T, g githubtest.GitHub, n int, author, text, kind string, value any) {
	t.Helper()
	marker, err := issue.EncodeMarker(kind, value)
	if err != nil {
		t.Fatal(err)
	}
	g.Edit(func(s *githubtest.State) { s.AddComment(n, author, text+"\n\n"+marker) })
}

// MarkOrigin marks issue 7 as filed for o.
func MarkOrigin(t *testing.T, g githubtest.GitHub, o issue.Origin) {
	t.Helper()
	marker, err := issue.EncodeMarker(issue.KindOrigin, o)
	if err != nil {
		t.Fatal(err)
	}
	g.Edit(func(s *githubtest.State) { s.Issue.Body += "\n\n" + marker })
}
