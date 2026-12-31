package githubtest

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The methods below read and change the state file g answers from, as a test
// and never as kindling: none of them counts as a write.

// State is the tracker as it is now. Changing it changes nothing.
func (g GitHub) State() *State { return LoadState(g.File) }

// Edit saves what change makes of the tracker.
func (g GitHub) Edit(change func(*State)) {
	st := g.State()
	change(st)
	st.Save(g.File)
}

// Add is State.Add.
func (g GitHub) Add(i github.Issue) { g.Edit(func(st *State) { st.Add(i) }) }

// AddOther adds i as a sub-issue of parent, if nonzero, blocked by blockers.
// Unlike Add it takes i as it is.
func (g GitHub) AddOther(i github.Issue, parent int, blockers ...github.Issue) {
	g.Edit(func(st *State) {
		if st.Others == nil {
			st.Others = map[int]OtherIssue{}
		}
		st.Others[i.Number] = OtherIssue{Issue: i, Parent: parent, Blockers: blockers}
	})
}

// Issue returns issue n as REST shows it, failing t if there is none.
func (g GitHub) Issue(t testing.TB, n int) github.Issue {
	t.Helper()
	st := g.State()
	if _, ok := st.Find(n); !ok {
		t.Fatalf("no issue #%d", n)
	}
	return st.View(n)
}

// Created returns the issues opened since the test began, by number. Those
// numbered from 100 are.
func (g GitHub) Created() []github.Issue {
	var found []github.Issue
	for _, i := range g.State().All() {
		if i.Number >= 100 {
			found = append(found, i)
		}
	}
	return found
}

// WriteCount is how often the write route, such as "PUT pulls/70/merge", was
// made.
func (g GitHub) WriteCount(route string) int {
	n := 0
	for _, w := range g.State().Writes {
		if w == route {
			n++
		}
	}
	return n
}

// CommentsOn returns the bodies of the comments on issue or pull request n that
// hold text.
func (g GitHub) CommentsOn(n int, text string) []string {
	var found []string
	for _, c := range g.State().Comments[n] {
		if strings.Contains(c.Body, text) {
			found = append(found, c.Body)
		}
	}
	return found
}

// RemoveLabel takes the label off issue 7, as the account "a".
func (g GitHub) RemoveLabel(name string) {
	g.Edit(func(st *State) {
		st.Issue.Labels = st.DropLabel(st.Issue.Number, st.Issue.Labels, name, "a")
	})
}

// RemovePRLabel takes the label off the pull request, as the account "a".
func (g GitHub) RemovePRLabel(name string) {
	g.Edit(func(st *State) {
		st.PR.Labels = st.DropLabel(st.PR.Number, st.PR.Labels, name, "a")
	})
}

// ClosePR closes the pull request unmerged.
func (g GitHub) ClosePR() { g.Edit(func(st *State) { st.PR.State = "closed" }) }

// ReplacePR closes the pull request and opens number in its place, with the
// same head and branch.
func (g GitHub) ReplacePR(number int) {
	g.Edit(func(st *State) {
		st.PR.State = "closed"
		st.OtherPRs = append(st.OtherPRs, *st.PR)
		pr := OpenPR(st.PR.Head.SHA, true)
		pr.Number, pr.Head.Ref = number, st.PR.Head.Ref
		st.PR = pr
	})
}

// ReviewClock is the time Review counts its minutes from.
var ReviewClock = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// Review is a pull request review of commit, submitted the given minutes after
// a fixed time.
func Review(login, state, commit string, minutes int) github.Review {
	return github.Review{
		ID:          int64(minutes),
		User:        github.User{Login: login},
		State:       state,
		CommitID:    commit,
		SubmittedAt: ReviewClock.Add(time.Duration(minutes) * time.Minute),
	}
}

// AddReview puts a Review on the pull request.
func (g GitHub) AddReview(login, state, commit string, minutes int) {
	g.Edit(func(st *State) { st.PRReviews = append(st.PRReviews, Review(login, state, commit, minutes)) })
}

// SetMain moves the default branch to sha, with the jobs run on it.
func (g GitHub) SetMain(sha string, jobs ...github.Job) {
	g.Edit(func(st *State) { st.MainSHA, st.MainJobs = sha, jobs })
}

// FailedJob is a completed CI job that failed.
func FailedJob(name string) github.Job {
	return github.Job{ID: 9, Name: name, Status: "completed", Conclusion: "failure", URL: "https://example.test/job/" + name}
}

// Labelled is an issue numbered n with the labels and nothing else.
func Labelled(n int, labels ...string) github.Issue {
	i := github.Issue{Number: n}
	for _, l := range labels {
		i.Labels = append(i.Labels, github.Label{Name: l})
	}
	return i
}

// SubIssue is an issue for State.SubIssues.
func SubIssue(n int, state, reason string) github.Issue {
	return github.Issue{ID: int64(n), Number: n, Title: fmt.Sprintf("part %d", n), State: state, StateReason: reason}
}
