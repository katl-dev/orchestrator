package scout

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func TestMain(m *testing.M) {
	if err := gitwstest.IsolateGit(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// checkout is a worktree of a real head with no development shell.
type checkout struct {
	*jobstest.Tree
	dir string
}

func (c checkout) Dir() string { return c.dir }

type noText struct{}

func (noText) IssueText(context.Context, issue.Snapshot) (string, error) { return "", nil }

// Reject repairing a usable report or storing a dropped site, which the
// architectural review would then be shown. If no site survives, the repair
// brief must identify the added ranges.
func TestSiteFiltering(t *testing.T) {
	const pkg = "package example\n\n"
	const existing = "func repoName() string { return \"repo\" }\n"
	const added = "func projectName() string { return \"repo\" }\n"
	candidate := func() issue.Candidate {
		return issue.Candidate{
			Added: issue.Range{Path: "b.go", Line: 3, Lines: 1},
			Does:  "resolve the repository name",
			Sites: []issue.Site{{
				At:      issue.Range{Path: "a.go", Line: 3, Lines: 1},
				Does:    "resolve the repository name",
				Used:    "used by status",
				Differs: "same name from the same input",
			}},
		}
	}
	encode := func(t *testing.T, candidates ...issue.Candidate) json.RawMessage {
		t.Helper()
		b, err := json.Marshal(result{Searched: []string{"name"}, Candidates: append([]issue.Candidate{}, candidates...)})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, tc := range []struct {
		name   string
		repair bool
	}{
		{name: "keep the surviving candidate"},
		{name: "repair when no candidate survives", repair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid, invalid := candidate(), candidate()
			invalid.Sites[0].At = invalid.Added
			otherSite := invalid.Sites[0]
			otherSite.At = issue.Range{Path: "a.txt", Line: 1, Lines: 1}
			invalid.Sites = append(invalid.Sites, otherSite)
			replies := []json.RawMessage{encode(t, valid, invalid)}
			if tc.repair {
				replies = []json.RawMessage{encode(t, invalid), encode(t)}
			}

			repo := gitwstest.NewRepo(t)
			const stable = "var stable = true\n"
			repo.Commit("main", map[string]string{"a.go": pkg + existing, "b.go": pkg + stable}, "existing code")
			head := repo.Commit("change", map[string]string{
				"a.go":  pkg + existing + "var anotherAddedSite = true\n",
				"b.go":  pkg + added + stable + "var newlyAddedSite = true\nvar alsoNew = true\n",
				"a.txt": "another added site\n",
			}, "add another resolver")
			repo.Fetch()
			dir, err := repo.WS.Checkout(t.Context(), 7, head)
			if err != nil {
				t.Fatal(err)
			}
			c := &jobstest.Context{Tree: checkout{&jobstest.Tree{}, dir}}
			c.Answer = func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
				if len(c.Turns) > len(replies) {
					return jobs.Reply{}, fmt.Errorf("turn %d is not scripted", len(c.Turns))
				}
				return jobs.Reply{Result: replies[len(c.Turns)-1], Session: "s1"}, nil
			}
			cfg := &config.Config{
				Architecture: config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1},
				Roles:        map[string]config.RoleSpec{config.RoleScout: {Profiles: []string{"two/c/low"}}},
			}
			job := New(func() *config.Config { return cfg }, func() string { return "origin/main" }, repo.WS, noText{})
			pr := &github.PR{Number: 70, State: "open"}
			pr.Head.SHA = head
			o := issue.Snapshot{Issue: github.Issue{Number: 7, State: "open"}, PR: pr}

			update, err := job.With(Order{}).Run(t.Context(), c, o)
			if err != nil {
				t.Fatal(err)
			}
			var doc issue.Document
			if err := update.Apply(7, &doc); err != nil {
				t.Fatal(err)
			}

			attempts := doc.Ledger.Attempts
			if len(attempts) != 1 || attempts[0].Outcome != ledger.OutcomeDone || attempts[0].Refused || attempts[0].Detail != "" {
				t.Fatalf("attempts = %+v, want one accepted report", attempts)
			}
			want := []issue.Candidate{valid}
			if tc.repair {
				want = []issue.Candidate{}
				if len(c.Turns) != 2 || c.Turns[1].Session != "s1" {
					t.Fatalf("turns = %+v, want one scout turn and one resumed repair", c.Turns)
				}
				for _, wanted := range []string{"candidates[0].sites[0].at", "added lines in `a.txt`: 1", "added lines in `b.go`: 3, 5-6"} {
					if !strings.Contains(c.Turns[1].Text, wanted) {
						t.Errorf("repair brief lacks %q: %s", wanted, c.Turns[1].Text)
					}
				}
			} else if len(c.Turns) != 1 {
				t.Fatalf("turns = %d, want no repair of a usable report", len(c.Turns))
			}
			reports := doc.PullRequests[70].Scouts
			if len(reports) != 1 || !reflect.DeepEqual(reports[0].Value.Candidates, want) || attempts[0].Candidates != len(want) {
				t.Fatalf("reports = %+v, attempt candidates %d, want %+v", reports, attempts[0].Candidates, want)
			}
		})
	}
}
