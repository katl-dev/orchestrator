package control

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func designed(outcome, head string) ledger.Attempt {
	return endedRow(config.RoleDesigner, outcome, withProfile("claude/fable/medium"), withHead(head))
}

func fixed(outcome, from, head string) ledger.Attempt {
	return endedRow(config.RoleFixer, outcome, withProfile("claude/sonnet/low"), withFrom(from), withHead(head))
}

// designPR is a design issue's open PR head h1, with the given CI state and
// ledger, and an approving review.
func designPR(ci issue.CIState, history ...ledger.Attempt) observed {
	return observed{
		Snapshot: issue.Snapshot{
			Author:   config.RoleDesigner,
			Issue:    openIssue(),
			PR:       openPR("h1", false),
			CI:       ci,
			Review:   &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
			Ledger:   ledger.Ledger{Attempts: history},
			CIFailed: []github.Job{{Name: "docs", Conclusion: "failure"}},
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
	f.edit(func(st *ghState) {
		st.Edges = map[int][]int{7: {8}, 9: {7}}
		st.Parents = map[int]int{7: 21, 21: 20, 10: 20}
		st.SubIssues = map[int][]github.Issue{20: {st.view(21), st.view(10)}, 21: {st.Issue}}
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
		{name: "replacement plan", replan: new(attemptRow(config.RoleTriager))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: f.state().view(7), Replan: tt.replan}}
			if tt.fix != nil {
				o.PR = openPR(tt.fix.Head, false)
			}
			if tt.replan != nil {
				o.Plan = inForce
			}
			brief, err := f.s.ImplementBrief(ctx, o.Snapshot, tt.fix)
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

	brief, err := f.s.ImplementBrief(ctx, issue.Snapshot{Issue: f.state().Issue}, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, brief, nil, []string{"## Linked work", "## Open epics"})
}

func TestDesignerBriefWithNoEpicsOrParent(t *testing.T) {
	f := newFixture(t)
	f.keepEpics(nil)

	o := observed{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: f.state().view(7)}}
	brief, err := f.s.ImplementBrief(context.Background(), o.Snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, brief, []string{"## Open epics", "There are no open epics.", "This issue has no parent."}, nil)
}

// A failed first read must not look like a successful read of an empty list.
func TestDesignerBriefWithUnknownEpics(t *testing.T) {
	f := newFixture(t)
	f.add(github.Issue{Number: 20, Title: "Releases", Type: typed(issue.TypeEpic), Body: withDoneWhen})
	f.edit(func(st *ghState) { st.FailOn = "GET issues?state=open&per_page=100" })

	ctx := context.Background()
	if err := f.s.keepEpics(ctx, nil); err == nil {
		t.Fatal("expected the first epic read to fail")
	}
	o := observed{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: f.state().view(7)}}
	brief, err := f.s.ImplementBrief(ctx, o.Snapshot, nil)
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
	brief, err = f.s.ImplementBrief(ctx, o.Snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, brief, []string{"- #20 Releases: top level, 0 direct children (open and closed)"},
		[]string{"The open epics are unknown"})
}

// A ledger that counts designer attempts as the implementer's, or not at all,
// leaves a design issue unlimited; counting only entries named designer
// strands the issues whose designer attempts were recorded as implementer's.
func TestDesignerAttemptsAreLimited(t *testing.T) {
	limits := config.Limits{Attempts: 3}
	for name, role := range map[string]string{"designer": config.RoleDesigner, "legacy implementer": config.RoleImplementer} {
		t.Run(name, func(t *testing.T) {
			a := endedRow(role, ledger.OutcomeChecksFailed)
			o := observed{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{a, a, a}}}}
			act := derive(o, limits)
			if act.kind != actTriage || !triageOf(act).Final || !strings.Contains(act.reason, "3 designer attempts") {
				t.Errorf("after 3 attempts: %v %q, want final triage naming designer attempts", act.kind, act.reason)
			}
			o.Ledger.Attempts = o.Ledger.Attempts[:2]
			if act := derive(o, limits); act.kind != actImplement {
				t.Errorf("after 2 attempts: %v, want another attempt", act.kind)
			}
		})
	}

	// The implementer's attempts on an ordinary issue are not the designer's.
	o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{designed(ledger.OutcomeChecksFailed, ""), designed(ledger.OutcomeChecksFailed, ""), designed(ledger.OutcomeChecksFailed, "")}}}}
	if act := derive(o, limits); act.kind != actImplement {
		t.Errorf("designer entries limited an ordinary issue: %v", act.kind)
	}
}

// A design issue's author is its designer: its done attempt wrote the head,
// whichever name the ledger recorded it under, and it resumes that session.
func TestDesignerIsTheAuthor(t *testing.T) {
	profiles := []string{"claude/fable/medium"}
	for _, role := range []string{config.RoleDesigner, config.RoleImplementer} {
		a := doneRow(role, withHead("h1"), withProfile(profiles[0]))
		a.Session = "s1"
		l := ledger.Ledger{Attempts: []ledger.Attempt{a}}
		if got := l.Author("h1", config.RoleDesigner); got == nil {
			t.Errorf("%s entry is not the designer's authorship", role)
		}
		if _, resume := author.Choose(l, config.RoleDesigner, profiles, func(string) bool { return true }); resume != "s1" {
			t.Errorf("%s entry: resume %q, want s1", role, resume)
		}
	}
	// A design issue's reviewer-side question: an implementer's work on an
	// ordinary issue is never attributed to a designer.
	l := ledger.Ledger{Attempts: []ledger.Attempt{designDone("h1")}}
	if l.Author("h1", config.RoleImplementer) != nil {
		t.Error("a designer entry was taken as the implementer's authorship")
	}
}

// Reject admitting designs without approval, including designs on own paths.
func TestDesignReviewGatesMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict string
		own     bool
		want    actionKind
		inLane  bool
	}{
		{name: "unreviewed", want: actReview},
		{name: "rejected", verdict: ledger.OutcomeChanges, want: actImplement},
		{name: "decision to settle", verdict: ledger.OutcomeDesign, want: actImplement},
		{name: "approved", verdict: ledger.OutcomeApprove, want: actQueue, inLane: true},
		{name: "unreviewed on own paths", own: true, want: actReview},
		{name: "approved on own paths", own: true, verdict: ledger.OutcomeApprove, want: actAskMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := designPR(issue.CISuccess, designDone("h1"))
			o.queueConfigured, o.mergeQueue.On = true, true
			if tc.own {
				o.own = []string{"kindling/README.md"}
			}
			if tc.verdict == "" {
				o.Review = nil
			} else {
				o.Review.Verdict = tc.verdict
				o.Ledger.Attempts = append(o.Ledger.Attempts, reviewRow(config.RoleDesignReviewer, tc.verdict, "h1"))
			}
			if entry, ok := o.laneEntry(); !ok || entry.inLane != tc.inLane {
				t.Errorf("lane = %+v, want in lane %t", entry, tc.inLane)
			}
			if act := derive(o, testLimits); act.kind != tc.want {
				t.Errorf("derive = %v (%s), want %v", act.kind, act.reason, tc.want)
			}
		})
	}
}

// Exhausted design review must go directly to Action needed, including when
// CI has also failed. The latest rejection's decision is the designer's to settle.
func TestDesignReviewExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name             string
		attempts, rounds int
		ci               issue.CIState
	}{
		{name: "rounds", attempts: 3, rounds: 1, ci: issue.CISuccess},
		{name: "rounds with failing CI", attempts: 3, rounds: 1, ci: issue.CIFailure},
		{name: "designer attempts", attempts: 1, rounds: 3, ci: issue.CISuccess},
		{name: "designer attempts with failing CI", attempts: 1, rounds: 3, ci: issue.CIFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := designPR(tc.ci, designDone("h1"), reviewRow(config.RoleDesignReviewer, ledger.OutcomeDesign, "h1"))
			o.Review.Verdict = ledger.OutcomeDesign
			limits := withTriage
			limits.Attempts, limits.ReviewRounds = tc.attempts, tc.rounds
			act := derive(o, limits)
			if act.kind != actEscalate || act.statement == nil || act.statement.Cause != ledger.CauseDesignReview || !ownsPath(act.statement.Cause) {
				t.Fatalf("derive = %+v, want direct design-review hold", act)
			}
		})
	}
}

func TestDesignCIFailureOnBehindHeadRebases(t *testing.T) {
	for _, tt := range []struct {
		name     string
		attempts []ledger.Attempt
	}{
		{name: "before a fixer attempt"},
		{name: "after a failed fixer attempt", attempts: []ledger.Attempt{fixed(ledger.OutcomeChecksFailed, "h1", "")}},
		{name: "after a triage retry", attempts: []ledger.Attempt{
			fixed(ledger.OutcomeChecksFailed, "h1", ""),
			triageRow(ledger.Triage{Action: ledger.TriageRetry}),
			kindlingRow(ledger.OutcomeDeferred),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := designPR(issue.CIFailure, append([]ledger.Attempt{designDone("h1")}, tt.attempts...)...)
			o.behind = true
			if act := derive(o, withTriage); act.kind != actRebase {
				t.Errorf("derive = %v (%s), want rebase", act.kind, act.reason)
			}
		})
	}
}

// Regression for the rule above being applied to every issue.
func TestOrdinaryChangeIsStillReviewed(t *testing.T) {
	o := designPR(issue.CISuccess, implemented("h1", 1))
	o.Author, o.Review = "", nil
	if act := derive(o, testLimits); act.kind != actReview {
		t.Errorf("green unreviewed ordinary PR: %v, want review", act.kind)
	}
}

// Wrong implementation: resuming the designer for a failed CI run, as for an
// ordinary issue, or fixing without bound.
func TestDesignCIFailureGoesToTheFixer(t *testing.T) {
	o := designPR(issue.CIFailure, designDone("h1"))
	act := derive(o, testLimits)
	if act.kind != actFix || fixOf(act) == nil || fixOf(act).Head != "h1" || len(fixOf(act).CI) != 1 {
		t.Fatalf("CI failure on a design PR: %+v, want the fixer on h1 with the failing job", act)
	}

	// The fixer's pushed fix is a rebase-like rewrite: the designer still
	// authored the head, and a second failure is fixed once more.
	o = designPR(issue.CIFailure, designDone("h1"), fixDone("h1", "h2"))
	o.PR = openPR("h2", false)
	if act := derive(o, testLimits); act.kind != actFix {
		t.Errorf("CI failing on the fixer's head: %v, want another fixer attempt", act.kind)
	}

	// A fixer that left the head failing the checks sends it to final triage.
	o = designPR(issue.CIFailure, designDone("h1"), fixed(ledger.OutcomeChecksFailed, "h1", ""))
	if act := derive(o, testLimits); act.kind != actTriage || !triageOf(act).Final {
		t.Errorf("after the fixer failed: %v, want final triage", act.kind)
	}

	// The loop is bounded by the attempt limit.
	o = designPR(issue.CIFailure, designDone("h1"),
		fixDone("h1", "h2"), fixDone("h2", "h3"), fixDone("h3", "h4"))
	o.PR = openPR("h4", false)
	if act := derive(o, testLimits); act.kind != actTriage || !triageOf(act).Final {
		t.Errorf("after %d fixer attempts: %v, want final triage", testLimits.Attempts, act.kind)
	}

	// The maintainer's request for changes still goes to the designer.
	o = designPR(issue.CISuccess, designDone("h1"))
	o.asked = true
	if act := derive(o, testLimits); act.kind != actImplement {
		t.Errorf("maintainer asked for changes: %v, want the designer", act.kind)
	}
}

// Wrong implementation: handing a failed round to the designer for ever, or
// resuming it after a mechanical failure, because rounds has no way out.
func TestRoundsGiveUp(t *testing.T) {
	calls := 0
	res, err := author.Rounds{
		Max: 3,
		Attempt: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
			calls++
			return jobs.Reply{Result: json.RawMessage(`{"status":"done"}`), Session: "s"}, nil
		},
		Check:     func() (bool, string, error) { return false, "link broken", nil },
		GiveUp:    func() string { return "the fixer could not make the checks pass" },
		CanResume: func(string) bool { return true },
	}.Run(attemptRow(""), "brief", "")
	if err != nil || calls != 1 || res.Record.Outcome != ledger.OutcomeChecksFailed || !strings.Contains(res.Record.Detail, "fixer") {
		t.Errorf("calls %d, outcome %q (%s), err %v; want one call ending checks_failed", calls, res.Record.Outcome, res.Record.Detail, err)
	}
}

// Wrong implementation: checking paths after the commit, or letting a
// designer's change to a .go file pass because the checks pass. The check runs
// on the uncommitted worktree, so untracked files count.
func TestChangeOutsideRolePathsFailsTheRound(t *testing.T) {
	r := gitwstest.NewRepo(t)
	r.Commit("main", map[string]string{"docs/a.md": "a\n", "main.go": "package main\n"}, "files")
	r.Fetch()
	ctx := context.Background()
	work, err := r.WS.Checkout(ctx, 1, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := &Kindling{ws: r.WS, cfg: holding(&config.Config{Roles: map[string]config.RoleSpec{
		config.RoleDesigner:    {Paths: []string{"docs/**", "AGENTS.md", "**/*.md"}},
		config.RoleImplementer: {},
	}})}

	write("docs/new/b.md")
	write("README.md")
	write("AGENTS.md")
	write("pkg/notes.md")
	if report, err := s.OutsidePaths(ctx, work, config.RoleDesigner); err != nil || report != "" {
		t.Fatalf("documentation paths: %q, %v; want none outside", report, err)
	}

	write("main.go")
	write("pkg/new.go")
	report, err := s.OutsidePaths(ctx, work, config.RoleDesigner)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"main.go", "pkg/new.go"} {
		if !strings.Contains(report, want) {
			t.Errorf("report does not name %s:\n%s", want, report)
		}
	}
	if strings.Contains(report, "notes.md") || strings.Contains(report, "b.md") {
		t.Errorf("report names a permitted path:\n%s", report)
	}

	if report, err := s.OutsidePaths(ctx, work, config.RoleImplementer); err != nil || report != "" {
		t.Errorf("a role with no paths is limited: %q, %v", report, err)
	}
}

// A resumed check round uses a short prompt while its session is alive.
// Restarting that round needs the task, failed check and result to revise.
func TestCheckRoundCarriesContextForAFreshSession(t *testing.T) {
	const task = "Implement lease renewal using the accepted plan."
	const previous = `{"status":"done","summary":"Renew after half the lease."}`
	const failedCheck = "The lease expired during the test."
	var turns []jobs.Turn
	res, err := author.Rounds{
		Max: 2,
		Attempt: func(_ *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
			turns = append(turns, turn)
			return jobs.Reply{Result: json.RawMessage(previous), Session: "author-session"}, nil
		},
		Check: func() (bool, string, error) {
			if len(turns) == 1 {
				return false, failedCheck, nil
			}
			return true, "", nil
		},
		CanResume: func(string) bool { return true },
	}.Run(attemptRow(""), task, "")
	if err != nil || res.Record.Outcome != ledger.OutcomeDone || len(turns) != 2 {
		t.Fatalf("rounds %+v, outcome %s, error %v", turns, res.Record.Outcome, err)
	}
	retry := turns[1]
	if retry.Session != "author-session" || !strings.Contains(retry.Text, failedCheck) {
		t.Errorf("warm retry lost its session or check report: %+v", retry)
	}
	for _, want := range []string{task, previous, failedCheck} {
		if !strings.Contains(retry.Fresh, want) {
			t.Errorf("fresh retry is missing %q: %s", want, retry.Fresh)
		}
	}
}
