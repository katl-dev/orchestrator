package observe

import (
	"log/slog"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// An approval of an earlier head holds exactly while the head makes the same
// change, and nothing but an approving review counts as one.
func TestApprovalFollowsTheChange(t *testing.T) {
	repo := gitwstest.NewRepo(t)
	commit := func(branch, file string) string {
		return repo.Commit(branch, map[string]string{file: "package main\n"}, branch)
	}
	approved := commit("approved", "main.go")
	rebased := func() string {
		repo.Run(repo.Origin, "checkout", "-q", "main")
		repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
		return commit("rebased", "main.go")
	}()
	changed := commit("changed", "other.go")
	repo.Fetch()

	for _, tt := range []struct {
		name, state, head string
		want              bool
	}{
		{"same head", "APPROVED", approved, true},
		{"rebased with the same diff", "APPROVED", rebased, true},
		{"changed diff", "APPROVED", changed, false},
		{"only a comment", "COMMENTED", approved, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, gh := controltest.NewGitHub(t, &githubtest.State{PRReviews: []github.Review{githubtest.Review("a", tt.state, approved, 1)}})
			rd := &Reader{
				Git:           repo.WS,
				GitHub:        gh,
				Log:           slog.New(slog.DiscardHandler),
				TrustedLogins: func() []string { return []string{"a"} },
				Self:          func() string { return "me" },
			}
			o := Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{PR: githubtest.OpenPR(tt.head, false), Author: config.RoleImplementer}}}

			if err := rd.observeApproval(t.Context(), &o, "origin/main"); err != nil {
				t.Fatal(err)
			}

			if o.MaintainerApproved != tt.want {
				t.Errorf("approved = %t, want %t", o.MaintainerApproved, tt.want)
			}
		})
	}
}

// Requiring the ready request's change to match before reading comments would
// drop the maintainer's reply and post a new request after it. Only a request
// for this change counts as asking.
func TestReplyToAnEarlierReadyRequestIsAsked(t *testing.T) {
	posted := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	reply := github.Comment{User: github.User{Login: "a"}, Body: "please rename it", CreatedAt: posted.Add(time.Minute)}
	for _, tt := range []struct {
		name, change     string
		comments         []github.Comment
		wantReady, asked bool
	}{
		{name: "request for this change", change: "now", wantReady: true},
		{name: "request for an earlier diff", change: "before"},
		{name: "reply to a request with no change recorded", comments: []github.Comment{reply}, asked: true},
		{name: "reply to a request for an earlier diff", change: "before", comments: []github.Comment{reply}, asked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rd := &Reader{Facts: &facts.Facts{
				Trusts:    func(string) bool { return true },
				Published: func(int64) bool { return false },
			}}
			o := Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{PR: githubtest.OpenPR("h1", false), Author: config.RoleImplementer}}}
			o.Change = "now"
			request := issue.DisplayRecord[issue.Ready]{Value: issue.Ready{Change: tt.change}, Display: issue.Display{CreatedAt: posted}}

			rd.observeReady(&o, []issue.DisplayRecord[issue.Ready]{request}, tt.comments)

			if o.Ready != tt.wantReady || o.Asked != tt.asked {
				t.Errorf("ready %t, asked %t; want %t, %t", o.Ready, o.Asked, tt.wantReady, tt.asked)
			}
		})
	}
}
