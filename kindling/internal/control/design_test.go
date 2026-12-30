package control

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// designPR is a design issue's open PR head h1, with the given CI state and
// ledger, and an approving review.
func designPR(ci issue.CIState, history ...ledger.Attempt) observe.Observation {
	return observe.Observation{
		Facts: decide.Facts{
			Snapshot: issue.Snapshot{
				Author:   config.RoleDesigner,
				Issue:    decidetest.OpenIssue(),
				PR:       githubtest.OpenPR("h1", false),
				CI:       ci,
				Review:   &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				Ledger:   ledger.Ledger{Attempts: history},
				CIFailed: []github.Job{{Name: "docs", Conclusion: "failure"}},
			},
		},
	}
}

// Listing only top-level or nonempty epics would hide possible placements.
func TestDesignerBriefShowsCurrentLinkedWorkAndOpenEpics(t *testing.T) {
	f := newFixture(t)
	f.add(github.Issue{Number: 8, Title: "Open prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Withheld dependant", User: github.User{Login: "outsider"}})
	f.add(github.Issue{Number: 10, State: "closed", Title: "Closed predecessor"})
	f.add(github.Issue{Number: 20, Title: "Releases", Type: typed(issue.TypeEpic), Body: withDoneWhen})
	f.add(github.Issue{Number: 21, Title: "Release controller", Type: typed(issue.TypeEpic), Body: withDoneWhen})
	f.add(github.Issue{Number: 22, Title: "Runner", Type: typed(issue.TypeEpic), Body: withDoneWhen})
	f.edit(func(st *githubtest.State) {
		st.Edges = map[int][]int{7: {8}, 9: {7}}
		st.Parents = map[int]int{7: 21, 21: 20, 10: 20}
		st.SubIssues = map[int][]github.Issue{20: {st.View(21), st.View(10)}, 21: {st.Issue}}
		st.RenderedWork = map[string]any{
			"author":   map[string]string{"login": "me"},
			"bodyHTML": `<a href="https://github.com/o/r/issues/10">#10</a>`,
		}
	})
	f.keepEpics(nil)

	ctx := context.Background()
	for _, tt := range []struct {
		name   string
		fix    *issue.Fix
		replan *ledger.Attempt
	}{
		{name: "initial"},
		{name: "fix", fix: &issue.Fix{Head: "h1", Asked: true}},
		{name: "replacement plan", replan: new(decidetest.AttemptRow(config.RoleTriager))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: f.state().View(7), Replan: tt.replan}}}
			if tt.fix != nil {
				o.PR = githubtest.OpenPR(tt.fix.Head, false)
			}
			if tt.replan != nil {
				o.Plan = decidetest.InForce
			}
			brief, err := briefsFor(f.s).ImplementBrief(ctx, o.Snapshot, tt.fix)
			if err != nil {
				t.Fatal(err)
			}
			_, sections, ok := strings.Cut(brief, "\n# Task\n")
			if !ok {
				t.Fatalf("brief missing task heading:\n%s", brief)
			}
			briefHas(t, sections, []string{
				"## Linked work",
				"o/r#8 (issue, open; blocker) Open prerequisite",
				"o/r#9 (issue, open; dependant)",
				"o/r#10 (issue, closed; outbound reference) Closed predecessor",
			}, nil)
			briefHas(t, sections, []string{
				"## Open epics\n\n" +
					"- #20 Releases: top level, 2 direct children (open and closed)\n" +
					"- #21 Release controller: parent epic #20, 1 direct children (open and closed)\n" +
					"- #22 Runner: top level, 0 direct children (open and closed)\n\n" +
					"This issue's parent is #21 Release controller.",
			}, nil)
			briefHas(t, brief, nil, []string{"Withheld dependant"})
		})
	}

	brief, err := briefsFor(f.s).ImplementBrief(ctx, issue.Snapshot{Issue: f.state().Issue}, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, brief, nil, []string{"## Linked work", "## Open epics"})
}

// A failed first read must not look like a successful read of an empty list.
func TestDesignerBriefWithUnknownEpics(t *testing.T) {
	f := newFixture(t)
	f.add(github.Issue{Number: 20, Title: "Releases", Type: typed(issue.TypeEpic), Body: withDoneWhen})
	f.edit(func(st *githubtest.State) { st.FailOn = "GET issues?state=open&per_page=100" })

	ctx := context.Background()
	if err := f.s.keepEpics(ctx, nil); err == nil {
		t.Fatal("expected the first epic read to fail")
	}
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: f.state().View(7)}}}
	brief, err := briefsFor(f.s).ImplementBrief(ctx, o.Snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, brief, []string{
		"## Open epics",
		"The open epics are unknown",
		"Search the tracker for an open epic before drafting a new one.",
		"This issue has no parent.",
	}, []string{"There are no open epics."})

	f.keepEpics(nil)
	brief, err = briefsFor(f.s).ImplementBrief(ctx, o.Snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, brief, []string{"- #20 Releases: top level, 0 direct children (open and closed)"},
		[]string{"The open epics are unknown"})
}

// Reject admitting designs without approval, including designs on own paths.
func TestDesignReviewGatesMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict string
		own     bool
		want    decide.ActionKind
		inLane  bool
	}{
		{name: "unreviewed", want: decide.ActReview},
		{name: "rejected", verdict: ledger.OutcomeChanges, want: decide.ActImplement},
		{name: "decision to settle", verdict: ledger.OutcomeDesign, want: decide.ActImplement},
		{name: "approved", verdict: ledger.OutcomeApprove, want: decide.ActQueue, inLane: true},
		{name: "unreviewed on own paths", own: true, want: decide.ActReview},
		{name: "approved on own paths", own: true, verdict: ledger.OutcomeApprove, want: decide.ActAskMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := designPR(issue.CISuccess, decidetest.DesignDone("h1"))
			o.MergeQueue.On = true
			if tc.own {
				o.Own = []string{"kindling/README.md"}
			}
			if tc.verdict == "" {
				o.Review = nil
			} else {
				o.Review.Verdict = tc.verdict
				o.Ledger.Attempts = append(o.Ledger.Attempts, decidetest.ReviewRow(config.RoleDesignReviewer, tc.verdict, "h1"))
			}
			if entry, ok := decide.LaneEntry(o.Facts); !ok || entry.InLane != tc.inLane {
				t.Errorf("lane = %+v, want in lane %t", entry, tc.inLane)
			}
			if act := deriveQueued(o, decidetest.Limits); act.Kind != tc.want {
				t.Errorf("derive = %v (%s), want %v", act.Kind, act.Reason, tc.want)
			}
		})
	}
}
