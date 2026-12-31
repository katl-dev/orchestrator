package triage

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// triaged runs a triage of o on order's terms with a triager that answers
// decision, and returns its brief and recorded attempt.
func triaged(t *testing.T, text issueText, order Order, o issue.Snapshot, decision ledger.Triage) (string, ledger.Attempt) {
	t.Helper()
	raw, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	c := &jobstest.Context{Answer: jobstest.Replies(string(raw))}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleTriager: {Profiles: []string{"two/c/low"}}}}
	update, err := New(func() *config.Config { return cfg }, func() string { return "main" }, text, fakeText{}).With(order).Run(t.Context(), c, o)
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	if err := update.Apply(o.Issue.Number, &doc); err != nil {
		t.Fatal(err)
	}
	return c.Turns[0].Text, *doc.Ledger.Last()
}

func contains(t *testing.T, brief string, present, absent []string) {
	t.Helper()
	for _, text := range present {
		if !strings.Contains(brief, text) {
			t.Errorf("brief missing %q:\n%s", text, brief)
		}
	}
	for _, text := range absent {
		if strings.Contains(brief, text) {
			t.Errorf("brief includes %q:\n%s", text, brief)
		}
	}
}

// Reject offering a triage the actions its terms rule out.
func TestBriefOffersOnlyTheTermsActions(t *testing.T) {
	const allowance, chain = "spent its ordinary triage allowance", "ends a chain of issues that triage filed"
	linked := []ledger.Attempt{}
	for range 4 {
		linked = append(linked, ledger.Attempt{Role: config.RoleTriager, Outcome: ledger.OutcomeDone, Final: true, Triage: &ledger.Triage{Action: ledger.TriageExisting}})
	}
	for _, tc := range []struct {
		name            string
		order           Order
		generation      int
		rows            []ledger.Attempt
		present, absent []string
	}{
		{name: "ordinary", present: []string{"retry", "close_issue"}, absent: []string{allowance, chain}},
		{name: "allowance", order: Order{Final: true}, present: []string{allowance, "Return `existing`", "return `maintainer`"}, absent: []string{chain, "retry", "close_issue", "task"}},
		{name: "generation", order: Order{Final: true}, generation: 2, present: []string{chain, "Return `existing`"}, absent: []string{allowance, "retry", "close_issue"}},
		{name: "links spent", order: Order{Final: true}, rows: linked, present: []string{"Only `maintainer` may be returned"}, absent: []string{"Return `existing`"}},
		{name: "found to stand", order: Order{FollowClosure: true}, present: []string{"close_issue is unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := issue.Snapshot{Issue: github.Issue{Number: 7}, Generation: tc.generation, Ledger: ledger.Ledger{Attempts: tc.rows}}

			brief, rec := triaged(t, fakeText{}, tc.order, o, ledger.Triage{Action: ledger.TriageMaintainer})

			contains(t, brief, tc.present, tc.absent)
			if rec.Final != tc.order.Final {
				t.Errorf("attempt = %+v", rec)
			}
		})
	}
}

// Reject closing an issue the designer just found to stand.
func TestClosureRefusedAfterTheIssueWasFoundToStand(t *testing.T) {
	_, rec := triaged(t, fakeText{}, Order{FollowClosure: true}, issue.Snapshot{Issue: github.Issue{Number: 7}}, ledger.Triage{Action: ledger.TriageClose})

	if rec.Outcome != ledger.OutcomeFailed || rec.Triage != nil {
		t.Errorf("attempt = %+v", rec)
	}
}

// triageFacts is the real facts over a fake GitHub holding st.
func triageFacts(t *testing.T, st *githubtest.State, dir string) (githubtest.GitHub, realText) {
	t.Helper()
	g, gh := controltest.NewGitHub(t, st)
	return g, realText{Facts: &facts.Facts{
		Log:        slog.New(slog.DiscardHandler),
		GitHub:     gh,
		Repo:       func() string { return "o/r" },
		Published:  func(int64) bool { return false },
		Trusts:     func(login string) bool { return login == "me" },
		DefaultRef: func() string { return "main" },
		Git:        issueDirs(dir),
		Waits:      func() *backlog.Graph { return nil },
	}}
}

type issueDirs string

func (d issueDirs) IssueDir(int) string { return string(d) }

func (issueDirs) LiteralMirrorGit(context.Context) func(...string) ([]byte, error) { return nil }

func openSeven() *githubtest.State {
	return &githubtest.State{Issue: github.Issue{Number: 7, State: "open", Title: "Change issue scope", User: github.User{Login: "me"}}}
}

// Reject losing the need after a refusal, looking back only one entry,
// omitting it from final triage, or showing it twice for a plain stop.
func TestBriefKeepsTheOriginalNeed(t *testing.T) {
	need := ledger.Need{
		Kind:    ledger.NeedPrerequisite,
		Summary: "Expiry support is missing.",
		What:    "The lease parser rejects the expiry field.",
		Why:     "The parser lives in a separate package.",
	}
	stop := ledger.Attempt{Role: config.RoleImplementer}
	stop.Stop(need)
	refusal := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeRefused, Detail: "#9 does not exist"}
	decision := ledger.Attempt{Role: config.RoleTriager, Outcome: ledger.OutcomeDone, Triage: &ledger.Triage{Action: ledger.TriageExisting, Issue: 9}}
	for _, tc := range []struct {
		name  string
		order Order
		rows  []ledger.Attempt
	}{
		{"link refusal", Order{}, []ledger.Attempt{stop, refusal}},
		{"link refusal in final triage", Order{Final: true}, []ledger.Attempt{stop, refusal}},
		{"refused triage decision", Order{}, []ledger.Attempt{stop, decision, refusal}},
		{"plain stop", Order{}, []ledger.Attempt{stop}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, text := triageFacts(t, openSeven(), t.TempDir())
			o := issue.Snapshot{Issue: openSeven().Issue, Ledger: ledger.Ledger{Attempts: tc.rows}}

			brief, _ := triaged(t, text, tc.order, o, ledger.Triage{Action: ledger.TriageMaintainer})

			present := []string{"**Need.** prerequisite", need.What, need.Why}
			if len(tc.rows) > 1 {
				present = append(present, refusal.Detail)
			}
			contains(t, brief, present, nil)
			if strings.Count(brief, "**Need.**") > 1 {
				t.Errorf("brief repeats the need:\n%s", brief)
			}
		})
	}
}

// A planner's split request reaches triage with what would remain.
func TestBriefShowsASplitRequest(t *testing.T) {
	stop := ledger.Attempt{Role: config.RolePlanner}
	stop.Stop(ledger.Need{Kind: ledger.NeedSplit, Summary: "Extract the parser", What: "Read lease files.", Why: "It lands first.", State: "Expire leases."})
	_, text := triageFacts(t, openSeven(), t.TempDir())

	brief, _ := triaged(t, text, Order{}, issue.Snapshot{Issue: openSeven().Issue, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{stop}}}, ledger.Triage{Action: ledger.TriageRetry})

	contains(t, brief, []string{"Read lease files.", "It lands first.", "**Remains.** Expire leases."}, nil)
}

// Triage needs the check failure and the post-release ledger in chronological
// order. The earlier allowance must not reappear as history.
func TestBriefOrdersEvidence(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)
	// The history limit must leave a valid line when trimming Unicode text.
	padding := strings.Repeat("x", 159-len("lease is missing its expiry "))
	stop := ledger.Attempt{Role: config.RoleImplementer, Profile: "two/c/low", Started: start}
	stop.Stop(ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Expiry support is missing.", What: "The lease has no expiry."})
	stop.Detail = "lease is missing\nits expiry " + padding + "é!"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "last-check.md"), []byte("Check failed: lease expiry is absent.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := openSeven()
	g, text := triageFacts(t, st, dir)
	g.Add(github.Issue{Number: 9, Title: "Lease expiry follow-up"})
	pr := &github.PR{Number: 70, State: "open"}
	pr.Head.SHA = "h1"
	o := issue.Snapshot{
		Issue:        st.Issue,
		PR:           pr,
		Plan:         &issue.Plan{Started: start, Text: "Build the scheduler"},
		LatestReview: &issue.Review{Summary: "s", Verdict: ledger.OutcomeDesign},
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
			{Role: config.RoleImplementer, Outcome: ledger.OutcomeChecksFailed, Detail: "obsolete diagnostic"},
			{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased},
			{Role: config.RolePlanner, Profile: "two/d/low", Outcome: ledger.OutcomeDone, Started: start},
			stop,
		}},
	}
	o.Ledger.Attempts[2].Plan = true

	brief, _ := triaged(t, text, Order{}, o, ledger.Triage{Action: ledger.TriageMaintainer})

	previous := -1
	for _, section := range []string{
		"# Issue #7",
		"## Why it stopped",
		"## Last check report\n\nCheck failed: lease expiry is absent.",
		"## Latest review",
		"Build the scheduler",
		"## History",
		"planner `two/d/low` done:",
		"- 2026-12-08 10:30 UTC implementer `two/c/low` stopped: lease is missing its expiry " + padding + "…\n",
		"Open pull request #70",
		"## Allowed actions",
		"## Other open issues\n\n- #9: Lease expiry follow-up",
	} {
		index := strings.Index(brief, section)
		if index <= previous {
			t.Fatalf("missing or misplaced %q in brief:\n%s", section, brief)
		}
		previous = index
	}
	contains(t, brief, nil, []string{"obsolete diagnostic"})
}

// Rejects a brief assembled from a list of admitted open issues, regex
// matching code references, or reporting a merged PR as merely closed.
func TestBriefShowsCurrentLinkedWork(t *testing.T) {
	st := openSeven()
	g, text := triageFacts(t, st, t.TempDir())
	g.Add(github.Issue{Number: 8, Title: "Open prerequisite"})
	g.Add(github.Issue{Number: 9, Title: "Withheld dependant", User: github.User{Login: "outsider"}})
	g.Add(github.Issue{Number: 10, State: "closed", Title: "Closed predecessor"})
	g.Add(github.Issue{Number: 11, State: "closed", Title: "Landed replacement", PullRequest: &github.IssuePR{MergedAt: new("2026-12-05")}})
	g.Edit(func(st *githubtest.State) {
		st.Edges = map[int][]int{7: {8}, 9: {7}}
		st.RenderedWork = map[string]any{
			"author":   map[string]string{"login": "me"},
			"bodyHTML": `<a href="https://github.com/o/r/issues/10">#10</a> <code>#12</code>`,
			"comments": map[string]any{"nodes": []any{
				map[string]any{"author": map[string]string{"login": "outsider"}, "bodyHTML": `<a href="/o/r/issues/13">#13</a>`},
			}},
			"timelineItems": map[string]any{"nodes": []any{
				map[string]any{"source": map[string]any{"number": 11, "repository": map[string]string{"nameWithOwner": "O/R"}}},
			}},
			"closedByPullRequestsReferences": map[string]any{"nodes": []any{
				map[string]any{"number": 11, "repository": map[string]string{"nameWithOwner": "o/r"}},
			}},
		}
	})

	brief, _ := triaged(t, text, Order{}, issue.Snapshot{Issue: st.Issue}, ledger.Triage{Action: ledger.TriageRetry})

	contains(t, brief, []string{
		"o/r#8 (issue, open; blocker)",
		"o/r#9 (issue, open; dependant)",
		"o/r#10 (issue, closed; outbound reference)",
		"o/r#11 (pull, merged; backlink, linked pull request)",
	}, []string{"Withheld dependant", "o/r#12", "o/r#13"})
}

// realText is facts.Facts with the recorded-issue read the loop supplies.
type realText struct{ *facts.Facts }

func (realText) RecordedIssue(context.Context, int) (github.Issue, error) { return github.Issue{}, nil }
