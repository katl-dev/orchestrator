package control

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

var reviewClock = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// review is a review by login, submitted minutes after the clock's start.
func review(login, state, commit string, minutes int) github.Review {
	return github.Review{
		ID: int64(minutes), User: github.User{Login: login}, State: state, CommitID: commit,
		SubmittedAt: reviewClock.Add(time.Duration(minutes) * time.Minute),
	}
}

func commitsOf(rs []github.Review) []string {
	var found []string
	for _, r := range rs {
		found = append(found, r.CommitID)
	}
	return found
}

// Only a trusted login's latest verdict counts, and the bot account's never
// does. Each case names the reading it rejects.
func TestReviewVerdicts(t *testing.T) {
	trusted := []string{"a", "b", "me"}
	for _, tt := range []struct {
		name      string
		reviews   []github.Review
		approvals []string // commits of the approving verdicts
		requests  int
	}{
		{"an approval", []github.Review{review("a", "APPROVED", "h1", 1)}, []string{"h1"}, 0},
		{"a login outside the list", []github.Review{review("stranger", "APPROVED", "h1", 1)}, nil, 0},
		// Trusting whoever kindling admits would let the bot's own review
		// approve its change.
		{"the bot, though listed", []github.Review{review("me", "APPROVED", "h1", 1)}, nil, 0},
		{"a request after an approval", []github.Review{review("a", "APPROVED", "h1", 1), review("a", "CHANGES_REQUESTED", "h1", 2)}, nil, 1},
		{"an approval after a request", []github.Review{review("a", "CHANGES_REQUESTED", "h1", 1), review("a", "APPROVED", "h2", 2)}, []string{"h2"}, 0},
		{"an approval and another login's request", []github.Review{review("a", "APPROVED", "h1", 1), review("b", "CHANGES_REQUESTED", "h1", 2)}, []string{"h1"}, 1},
		{"a comment after an approval", []github.Review{review("a", "APPROVED", "h1", 1), review("a", "COMMENTED", "h2", 2)}, []string{"h1"}, 0},
		{"a pending review", []github.Review{review("a", "PENDING", "h1", 1)}, nil, 0},
		// Falling back to the first approval would bring back what the
		// maintainer withdrew.
		{"a dismissal after two approvals", []github.Review{review("a", "APPROVED", "h1", 1), review("a", "APPROVED", "h2", 2), review("a", "DISMISSED", "h2", 3)}, nil, 0},
		{"a dismissed request", []github.Review{review("a", "CHANGES_REQUESTED", "h1", 1), review("a", "DISMISSED", "h1", 2)}, nil, 0},
		// The API lists reviews oldest first, but the verdict is the latest
		// by time and not by position.
		{"out of order", []github.Review{review("a", "CHANGES_REQUESTED", "h1", 2), review("a", "APPROVED", "h1", 1)}, nil, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := reviewVerdicts(tt.reviews, trusted, "me")
			if !slices.Equal(commitsOf(got.approvals), tt.approvals) || len(got.requests) != tt.requests {
				t.Errorf("approvals %v, requests %d; want %v, %d", commitsOf(got.approvals), len(got.requests), tt.approvals, tt.requests)
			}
		})
	}
}

// reviewed adds a review of the pull request to GitHub's state.
func (f *fixture) reviewedBy(login, state, commit string, minutes int) {
	f.t.Helper()
	f.edit(func(st *githubtest.State) { st.PRReviews = append(st.PRReviews, review(login, state, commit, minutes)) })
}

func (f *fixture) mergedHead() string { return f.state().MergedSHA }

// waitingPR is a pull request that changes kindling, approved by its reviewer
// and green, after the pass that asked the maintainer.
func waitingPR(t *testing.T) (*fixture, string) {
	f := newFixture(t)
	head := f.approvedPR(write(t, "kindling/main.go"))
	f.must()
	if githubtest.MergeRequested(f.state()) || len(f.requests()) != 1 {
		t.Fatalf("writes = %q, %d requests", f.state().Writes, len(f.requests()))
	}
	return f, head
}

func TestKindlingMergesItselfOnlyAfterTheMaintainerApproves(t *testing.T) {
	t.Run("an approval of the head leads to a merge guarded by it", func(t *testing.T) {
		f, head := waitingPR(t)
		f.must()
		if githubtest.MergeRequested(f.state()) {
			t.Fatal("merged without an approval")
		}
		f.reviewedBy("a", "APPROVED", head, 1)
		f.must()
		if st := f.state(); !githubtest.MergeRequested(st) || f.mergedHead() != head || len(f.requests()) != 1 {
			t.Errorf("writes = %q, merged %q, %d requests", st.Writes, f.mergedHead(), len(f.requests()))
		}
	})
	t.Run("an approval by anyone else leads to none", func(t *testing.T) {
		f, head := waitingPR(t)
		f.reviewedBy("stranger", "APPROVED", head, 1)
		f.reviewedBy("me", "APPROVED", head, 2)
		f.must()
		f.must()
		if st := f.state(); githubtest.MergeRequested(st) || len(f.requests()) != 1 {
			t.Errorf("writes = %q", st.Writes)
		}
	})
	t.Run("a comment review is no approval", func(t *testing.T) {
		f, head := waitingPR(t)
		f.reviewedBy("a", "COMMENTED", head, 1)
		f.must()
		if githubtest.MergeRequested(f.state()) {
			t.Error("merged on a comment")
		}
	})
	t.Run("a request for changes withdraws it and sends the head back", func(t *testing.T) {
		f, head := waitingPR(t)
		f.reviewedBy("a", "APPROVED", head, 1)
		f.next() // read, not stored
		f.reviewedBy("b", "CHANGES_REQUESTED", head, 2)
		// The author started before the request, as it did.
		got := f.next()
		if got.Kind != decide.ActImplement || !decidetest.FixOf(got.Job).Asked {
			t.Fatalf("next = %v (%s), want the author", got.Kind, got.Reason)
		}
		f.must()
		if githubtest.MergeRequested(f.state()) {
			t.Error("merged after a request for changes")
		}
	})
	t.Run("a dismissed approval no longer holds", func(t *testing.T) {
		f, head := waitingPR(t)
		f.reviewedBy("a", "APPROVED", head, 1)
		f.reviewedBy("a", "DISMISSED", head, 2)
		f.must()
		if githubtest.MergeRequested(f.state()) {
			t.Error("merged after the approval was dismissed")
		}
	})
	t.Run("the reviewer's approval is still needed", func(t *testing.T) {
		f, head := waitingPR(t)
		f.reviewedBy("a", "APPROVED", head, 1)
		f.seed(func(d *issue.Document) { d.EditPR(70, func(p *issue.PullRequestRecords) { p.Reviews = nil }) })
		if got := f.next(); got.Kind != decide.ActReview {
			t.Errorf("next = %v (%s), want the reviewer", got.Kind, got.Reason)
		}
	})
}

// A rebase that keeps the diff keeps the approval and asks nothing again. A
// head whose diff differs voids it, and asks again.
func TestApprovalFollowsTheChangeAcrossRebases(t *testing.T) {
	rewrite := func(f *fixture, edit func(dir string)) string {
		t.Helper()
		r := f.repo
		r.Run(r.Origin, "checkout", "-q", "kindling/issue-7")
		edit(r.Origin)
		r.Run(r.Origin, "add", "-A")
		r.Run(r.Origin, "commit", "-q", "--amend", "-m", "rewritten")
		head := r.Run(r.Origin, "rev-parse", "HEAD")
		r.Run(r.Origin, "checkout", "-q", "main")
		f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
		return head
	}
	t.Run("kept", func(t *testing.T) {
		f, head := waitingPR(t)
		f.reviewedBy("a", "APPROVED", head, 1)
		rebased := rewrite(f, func(string) {})
		if rebased == head {
			t.Fatal("the head did not move")
		}
		f.record(decidetest.Implemented(head, 1), decidetest.RebasedRow(head, rebased))
		f.approve(rebased)
		f.must()
		if st := f.state(); !githubtest.MergeRequested(st) || f.mergedHead() != rebased || len(f.requests()) != 1 {
			t.Errorf("writes = %q, merged %q, %d requests", st.Writes, f.mergedHead(), len(f.requests()))
		}
	})
	t.Run("changed", func(t *testing.T) {
		f, head := waitingPR(t)
		f.reviewedBy("a", "APPROVED", head, 1)
		changed := rewrite(f, write(t, "kindling/other.go"))
		f.record(decidetest.Implemented(head, 1), decidetest.RebasedRow(head, changed))
		f.approve(changed)
		f.must()
		f.must()
		if st := f.state(); githubtest.MergeRequested(st) || len(f.requests()) != 2 {
			t.Errorf("writes = %q, %d requests", st.Writes, len(f.requests()))
		}
		if !strings.Contains(f.requests()[1], "kindling/other.go") {
			t.Errorf("the second request does not name the new path:\n%s", f.requests()[1])
		}
		// Approving the new head is then enough.
		f.reviewedBy("a", "APPROVED", changed, 2)
		f.must()
		if !githubtest.MergeRequested(f.state()) || f.mergedHead() != changed {
			t.Errorf("writes = %q", f.state().Writes)
		}
	})
}

// push adds a commit to the issue's branch, as an attempt's push does, and
// makes it the pull request's head.
func (f *fixture) push(edit func(dir string)) string {
	f.t.Helper()
	r := f.repo
	r.Run(r.Origin, "checkout", "-q", "kindling/issue-7")
	edit(r.Origin)
	r.Run(r.Origin, "add", "-A")
	r.Run(r.Origin, "commit", "-q", "-m", "push")
	head := r.Run(r.Origin, "rev-parse", "HEAD")
	r.Run(r.Origin, "checkout", "-q", "main")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
	return head
}

// attemptAt is an attempt that wrote head from from, started minutes after the
// reviews' clock.
func attemptAt(role, from, head string, minutes int) ledger.Attempt {
	return decidetest.DoneRow(role, decidetest.WithProfile("claude/sonnet/medium"), decidetest.WithFrom(from), decidetest.WithHead(head), decidetest.WithStarted(reviewClock.Add(time.Duration(minutes)*time.Minute)))
}

// A request for changes stands until an author attempt that began after it
// answers it. A resolver that rewrote the diff on the way is no answer, so the
// author still gets the review's text, and the head is not offered for approval
// again meanwhile.
func TestRequestStandsUntilAnAuthorAttemptAnswersIt(t *testing.T) {
	f, head := waitingPR(t)
	authorRow := attemptAt("implementer", "", head, -60)
	f.record(authorRow)

	request := review("a", "CHANGES_REQUESTED", head, 1)
	request.Body = "Rename the helper, then document it."
	f.edit(func(st *githubtest.State) { st.PRReviews = append(st.PRReviews, request) })

	// The head conflicted with the default branch, and a resolver changed the
	// diff without addressing the review.
	resolved := f.push(write(t, "kindling/resolved.go"))
	f.record(authorRow, attemptAt("resolver", head, resolved, 30))
	f.approve(resolved)

	ctx := t.Context()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	got := deriveUnder(f.s, o, f.s.config().Limits)
	if got.Kind != decide.ActImplement || decidetest.FixOf(got.Job) == nil || !decidetest.FixOf(got.Job).Asked {
		t.Fatalf("after the resolver: %v (%s), want the author with the request", got.Kind, got.Reason)
	}
	// Render the author's brief from the fix input that carries the observed review.
	brief, err := f.s.briefs.ImplementBrief(ctx, o.Snapshot, decidetest.FixOf(got.Job))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(brief, request.Body) {
		t.Errorf("brief lacks the review's text:\n%s", brief)
	}

	// An author attempt that began after the request answers it. The head is then
	// offered for approval again, and the standing request still withholds it.
	answer := f.push(write(t, "kindling/answer.go"))
	f.record(authorRow, attemptAt("resolver", head, resolved, 30), attemptAt("implementer", resolved, answer, 60))
	f.approve(answer)
	if got := f.next(); got.Kind != decide.ActAskMerge {
		t.Fatalf("after the author: %v (%s), want the maintainer asked", got.Kind, got.Reason)
	}
	f.must()
	f.reviewedBy("b", "APPROVED", answer, 90)
	f.must()
	if githubtest.MergeRequested(f.state()) {
		t.Fatal("merged while a request for changes stands")
	}
	f.reviewedBy("a", "APPROVED", answer, 91)
	f.must()
	if !githubtest.MergeRequested(f.state()) || f.mergedHead() != answer {
		t.Errorf("writes = %q, merged %q", f.state().Writes, f.mergedHead())
	}
}

// Requiring the ready request's change to match before reading comments would
// drop the maintainer's reply and post a new request after it.
func TestReplyToAnEarlierReadyRequestReachesTheAuthor(t *testing.T) {
	t.Run("request from an earlier build has no change recorded", func(t *testing.T) {
		f, _ := waitingPR(t)
		f.seed(func(d *issue.Document) {
			d.EditPR(70, func(p *issue.PullRequestRecords) {
				for i := range p.MergeRequests {
					p.MergeRequests[i].Value.Change = ""
				}
			})
		})
		f.edit(func(st *githubtest.State) { st.AddComment(70, "a", "please rename it") })
		if got := f.next(); got.Kind != decide.ActImplement || decidetest.FixOf(got.Job) == nil || !decidetest.FixOf(got.Job).Asked {
			t.Fatalf("next = %v (%s), want the author", got.Kind, got.Reason)
		}
	})

	t.Run("request for the diff before a resolver rewrite", func(t *testing.T) {
		f, head := waitingPR(t)
		f.edit(func(st *githubtest.State) { st.AddComment(70, "a", "please rename it") })
		resolved := f.push(write(t, "kindling/resolved.go"))
		f.record(append(f.ledger(), attemptAt("resolver", head, resolved, 30))...)
		f.approve(resolved)
		if got := f.next(); got.Kind != decide.ActImplement || decidetest.FixOf(got.Job) == nil || !decidetest.FixOf(got.Job).Asked {
			t.Fatalf("next = %v (%s), want the author", got.Kind, got.Reason)
		}
	})
}
