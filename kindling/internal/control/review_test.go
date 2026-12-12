package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

// scriptedReviewer returns the next scripted result on each run and reports a
// session it can resume. The session's usage is cumulative, 3 tokens after the
// first run and 5 after the second.
type scriptedReviewer struct {
	results    []string
	usage      [][]agent.Usage
	scripts    []string // optional commands run in the attempt checkout
	unfinished []int    // runs that report usage before their script blocks

	mu    sync.Mutex
	specs []agent.Spec
}

func (*scriptedReviewer) Name() string                     { return "two" }
func (*scriptedReviewer) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (h *scriptedReviewer) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.specs = append(h.specs, spec)
	if len(h.specs) > len(h.results) {
		return agent.Launch{}, fmt.Errorf("run %d is not scripted", len(h.specs))
	}
	i := len(h.specs) - 1
	report := fmt.Sprintf("printf '%%d\\n' %d", i)
	if i < len(h.scripts) && h.scripts[i] != "" {
		script := h.scripts[i] + "\n" + report
		if slices.Contains(h.unfinished, i) {
			script = report + "\n" + h.scripts[i]
		}
		return agent.Launch{Argv: []string{"bash", "-ec", script}}, nil
	}
	return agent.Launch{Argv: []string{"printf", "%d", fmt.Sprint(i)}}, nil
}

func (h *scriptedReviewer) Decode(stream io.Reader, emit func(agent.Event) error) error {
	out, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	var run int
	if _, err := fmt.Sscan(string(out), &run); err != nil {
		return fmt.Errorf("fake run did not report its number: %q", out)
	}
	if err := emit(agent.Event{Kind: agent.EventSession, Session: "s1"}); err != nil {
		return err
	}
	usage := []agent.Usage{{Input: int64(3 + 2*run)}}
	if h.usage != nil {
		usage = h.usage[run]
	}
	for _, u := range usage {
		if err := emit(agent.Event{Kind: agent.EventUsage, Usage: u}); err != nil {
			return err
		}
	}
	if slices.Contains(h.unfinished, run) {
		return nil
	}
	for _, e := range []agent.Event{
		{Kind: agent.EventResult, Result: []byte(h.results[run])},
		{Kind: agent.EventEnd},
	} {
		if err := emit(e); err != nil {
			return err
		}
	}
	return nil
}

var reviewerTemplate = func() *roles.Template {
	tmpl, err := roles.Load("reviewer")
	if err != nil {
		panic(err)
	}
	return tmpl
}()

const reviewEvidence = "The cited line shows the behaviour."

// reviewResultJSON renders findings and their follow-ups in the template's shape.
func reviewResultJSON(verdict string, findings ...Finding) string {
	entries := make([]templateFinding, 0, len(findings))
	for _, f := range findings {
		if f.Severity == severityFollowUp {
			continue
		}
		entry := templateFinding{
			At: f.Location, Question: reviewpolicy.Defect, Origin: reviewpolicy.Change, Trigger: reviewpolicy.Ordinary,
			Consequence: reviewpolicy.WrongResult, Effect: f.Body, OnMain: "The prior behaviour holds.",
			Elsewhere: []Location{}, Evidence: reviewEvidence, Title: "Address the finding",
			DoneWhen: "The cited case works.",
		}
		switch {
		case f.Severity == severityNit:
			entry.Consequence = reviewpolicy.Cosmetic
			line := "local := count(items)"
			entry.Edit = []templateLineEdit{{At: f.Location, Text: &line, Replace: []string{"itemCount := count(items)"}}}
		case f.Ground == groundDoneWhen:
			entry.Question = reviewpolicy.DoneWhen
		case f.Ground == groundRule:
			entry.Question = reviewpolicy.Rule
		}
		if f.Carries != 0 {
			carries := strconv.Itoa(f.Carries)
			entry.Carries = &carries
		}
		entries = append(entries, entry)
	}
	var openDecision *string
	if verdict == outcomeDesign {
		decision := "Choose which behaviour the design requires."
		openDecision = &decision
	}
	return mustJSON(map[string]any{
		"summary": "s", "findings": entries, "open_decision": openDecision,
		"follow_ups": renderFollowUps(followUpDrafts(findings)),
	})
}

func blockingAt(path string, line int, ground string, carries int) Finding {
	return Finding{Location: Location{Path: path, Line: line}, Severity: severityBlocking, Ground: ground, Carries: carries, Body: fmt.Sprintf("defect at %s:%d", path, line)}
}

// reviewFixture prepares a pull request on branch kindling/issue-7 whose head
// is returned, with the scripted reviewer configured. With earlier set, the head
// changes only line 5 of a.go. The pull request holds a review of the previous
// commit with the supplied findings, defaulting to a nit and a blocker at a.go:2.
func reviewFixture(t *testing.T, h *scriptedReviewer, earlier bool, earlierProfile string, findings ...Finding) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "m", Family: "x", Price: agent.Price{Input: 1e6}}}
	f.fakeDelivery(h)

	r := f.repo
	r.commit("main", map[string]string{"kindling/main.go": "package main\n"}, "kindling")
	lines := func(five string) string {
		var b strings.Builder
		for i := 1; i <= 10; i++ {
			text := fmt.Sprintf("line %d", i)
			if i == 5 {
				text = five
			}
			b.WriteString(text + "\n")
		}
		return b.String()
	}
	reviewed := r.commit("kindling/issue-7", map[string]string{"a.go": lines("line 5")}, "first")
	head := reviewed
	if earlier {
		head = r.commit("kindling/issue-7", map[string]string{"a.go": lines("line five")}, "second")
	}
	f.edit(func(st *ghState) {
		pr := openPR(head, true)
		pr.Head.Ref = "kindling/issue-7"
		st.PR = pr
		st.Message = "Change it\n\nKindling-Refs: #7\n"
	})
	if earlier {
		if len(findings) == 0 {
			findings = []Finding{nitAt("a.go", 1), blockingAt("a.go", 2, groundRule, 0)}
		}
		f.seedReview(Review{
			Head: reviewed, Verdict: outcomeChanges, Profile: earlierProfile,
			Findings: findings,
		})
	}
	return f, head
}

func (f *fixture) runReview() error {
	f.t.Helper()
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.s.reviewJob(ctx, o, "two/c/low")
}

// postedReviews returns the reviews on the pull request, oldest first.
func (f *fixture) postedReviews() []Review {
	f.t.Helper()
	var reviews []Review
	for _, r := range f.document().PullRequests[70].Reviews {
		reviews = append(reviews, r.Value)
	}
	return reviews
}

func (f *fixture) reviewerAttempts() []Attempt {
	var found []Attempt
	for _, a := range f.ledger() {
		if a.Role == config.RoleReviewer {
			found = append(found, a)
		}
	}
	return found
}

// A finding without a trigger is refused and the reviewer repairs it in
// the same session. It rejects accepting the finding, a repair that starts a
// fresh session, a repair priced as if it were a full run, and posting a result
// that is still invalid.
func TestInvalidFindingGetsTheRepairTurn(t *testing.T) {
	repaired := reviewResultJSON(outcomeChanges, blockingAt("a.go", 3, groundRegression, 0))
	invalid := strings.Replace(repaired, `"trigger":"ordinary"`, `"trigger":null`, 1)

	t.Run("repaired", func(t *testing.T) {
		h := &scriptedReviewer{
			results: []string{invalid, repaired},
			usage: [][]agent.Usage{
				{{Input: 1}, {Model: "free", CacheRead: 9}, {Input: 3}},
				{{Input: 5}},
			},
		}
		f, _ := reviewFixture(t, h, false, "")
		f.s.config().Models["two/free"] = config.Model{ID: "free"}
		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 2 || h.specs[0].Resume != "" || h.specs[1].Resume != "s1" {
			t.Fatalf("runs = %+v, want a fresh run and then s1", h.specs)
		}
		if !strings.Contains(h.specs[1].Brief, "findings[0].trigger") {
			t.Errorf("repair brief does not name findings[0].trigger:\n%s", h.specs[1].Brief)
		}
		reviews := f.postedReviews()
		if len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0].Ground != groundRegression {
			t.Fatalf("posted reviews %+v, want one with the repaired finding", reviews)
		}
		attempts := f.reviewerAttempts()
		if len(attempts) != 1 || attempts[0].Outcome != outcomeChanges {
			t.Fatalf("reviewer ledger entries %+v, want one changes", attempts)
		}
		// 3 tokens for the first run and 2 more for the resumed one, at $1 a token.
		if math.Abs(attempts[0].Cost-5) > 1e-9 {
			t.Errorf("cost = %v, want 5", attempts[0].Cost)
		}
		wantUsage := []modelUsage{
			{Tokens: agent.Usage{Model: "free", CacheRead: 9}},
			{Tokens: agent.Usage{Model: "m", Input: 5}, Price: agent.Price{Input: 1e6}},
		}
		if got := attempts[0].Usage; !slices.Equal(got, wantUsage) {
			t.Errorf("usage = %+v, want %+v", got, wantUsage)
		}
		wantBaseline := []agent.Usage{{Model: "free", CacheRead: 9}, {Model: "m", Input: 5}}
		if got := attempts[0].SessionUsage; !slices.Equal(got, wantBaseline) {
			t.Errorf("session usage = %+v, want %+v", got, wantBaseline)
		}
	})

	t.Run("still invalid", func(t *testing.T) {
		h := &scriptedReviewer{results: []string{invalid, invalid}}
		f, _ := reviewFixture(t, h, false, "")
		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 2 {
			t.Errorf("runs = %d, want exactly one repair turn", len(h.specs))
		}
		if reviews := f.postedReviews(); len(reviews) != 0 {
			t.Errorf("posted %+v, want no review", reviews)
		}
		attempts := f.reviewerAttempts()
		if len(attempts) != 1 || attempts[0].Outcome != outcomeFailed || !strings.Contains(attempts[0].Detail, "findings[0].trigger") {
			t.Fatalf("reviewer ledger entries %+v, want one failed naming the problem", attempts)
		}

		again := observed{issue: openIssue(), ledger: Ledger{Attempts: append(attempts, attempts[0])}}
		if act := derive(again, testLimits); act.kind != actEscalate || act.statement.Cause != causeRefused {
			t.Errorf("a second refusal gave %+v, want a hold for the refused result", act)
		}
	})
}

// Replacing an interrupted repair session must supply the original review
// brief and refused findings as well as the instructions for repairing them.
func TestInterruptedReviewRepairRestartsWithItsFindings(t *testing.T) {
	repaired := reviewResultJSON(outcomeChanges, blockingAt("a.go", 3, groundRegression, 0))
	invalid := strings.Replace(repaired, `"trigger":"ordinary"`, `"trigger":null`, 1)
	repairStarted := filepath.Join(t.TempDir(), "repair-started")
	h := &scriptedReviewer{
		results: []string{invalid, repaired, repaired},
		scripts: []string{"", fmt.Sprintf(`touch %q
while :; do sleep 0.05; done`, repairStarted)},
	}
	f, _ := reviewFixture(t, h, false, "")
	s := f.s
	s.config().Slots = 1
	s.setRanksLocked(map[int]rankKey{8: {number: 8, priority: p0}})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(func() { cancel(); s.jobs.Wait() })
	o, err := s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.start(ctx, o, action{kind: actReview}, "review", func(ctx context.Context) error {
		return s.reviewJob(ctx, o, "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "resumed repair child", func() bool {
		_, err := os.Stat(repairStarted)
		return err == nil
	})
	urgent := observed{issue: github.Issue{Number: 8}}
	releaseP0 := make(chan struct{})
	runP0 := func(ctx context.Context) error {
		select {
		case <-releaseP0:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := s.start(ctx, urgent, action{kind: actImplement}, "implement", runP0); err != nil {
		t.Fatal(err)
	}
	if n := nextPriorityIssue(t, ctx, s); n != 8 {
		t.Fatalf("next issue = %d, want 8", n)
	}
	if err := s.start(ctx, urgent, action{kind: actImplement}, "implement", runP0); err != nil {
		t.Fatal(err)
	}
	s.queue.done(8)
	// Let the reviewer claim its next slot while p0 owns it. The single-step
	// fixture does not reconcile the p0 issue again after the job requeues it.
	eventually(t, "interrupted reviewer to request its slot", func() bool {
		return s.claimCount() == 1
	})
	close(releaseP0)
	s.jobs.Wait()

	if len(h.specs) != 3 {
		t.Fatalf("got %d launches, want initial review, resumed repair and fresh continuation", len(h.specs))
	}
	if h.specs[1].Resume != "s1" || h.specs[2].Resume != "" {
		t.Errorf("repair resumed %q and continuation resumed %q, want s1 and a fresh session", h.specs[1].Resume, h.specs[2].Resume)
	}
	for _, want := range []string{h.specs[0].Brief, invalid, "findings[0].trigger"} {
		if !strings.Contains(h.specs[2].Brief, want) {
			t.Errorf("fresh repair is missing %q: %s", want, h.specs[2].Brief)
		}
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0].Ground != groundRegression {
		t.Errorf("posted reviews %+v, want one with the repaired finding", reviews)
	}
}

// Rewriting the issue's ledger after a rate change must keep the old row's
// rate and charge and apply the new rate to the new row.
func TestReviewLedgerKeepsHistoricalRatesAndSpend(t *testing.T) {
	approved := reviewResultJSON(outcomeApprove)
	h := &scriptedReviewer{
		results: []string{approved, approved},
		usage:   [][]agent.Usage{{{Input: 3}}, {{Input: 3}}},
	}
	f, _ := reviewFixture(t, h, false, "")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	model := f.s.config().Models["two/c"]
	model.Price.Input = 2e6
	f.s.config().Models["two/c"] = model
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || h.specs[0].Resume != "" || h.specs[1].Resume != "" {
		t.Fatalf("runs = %+v, want two fresh runs", h.specs)
	}

	attempts := f.reviewerAttempts()
	if len(attempts) != 2 {
		t.Fatalf("reviewer ledger entries = %+v, want two", attempts)
	}
	first := modelUsage{Tokens: agent.Usage{Model: "m", Input: 3}, Price: agent.Price{Input: 1e6}}
	second := modelUsage{Tokens: agent.Usage{Model: "m", Input: 3}, Price: agent.Price{Input: 2e6}}
	if attempts[0].Cost != 3 || !slices.Equal(attempts[0].Usage, []modelUsage{first}) ||
		attempts[1].Cost != 6 || !slices.Equal(attempts[1].Usage, []modelUsage{second}) {
		t.Errorf("reviewer ledger entries = %+v, want charges of $3 and $6 with their applied rates", attempts)
	}
	var ledgers []string
	for _, comment := range f.state().Comments[7] {
		if comment.User.Login == "me" && strings.Contains(comment.Body, markerPrefix(kindLedger)) {
			ledgers = append(ledgers, comment.Body)
		}
	}
	if len(ledgers) != 1 ||
		!strings.Contains(ledgers[0], "| 3 / 0 / 0 / 0 | $3.00 |") ||
		!strings.Contains(ledgers[0], "| 3 / 0 / 0 / 0 | $6.00 |") ||
		!strings.Contains(ledgers[0], "Total recorded spend: $9.00") {
		t.Errorf("posted ledger comments = %q, want one with both rows and a $9.00 total", ledgers)
	}
}

// A first review has no earlier review, so its blocking findings stay wherever
// they are. It rejects applying the later-round rule with no earlier review.
func TestFirstRoundBlockingFindingIsNotDemoted(t *testing.T) {
	h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundDoneWhen, 0))}}
	f, _ := reviewFixture(t, h, false, "")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Verdict != outcomeChanges || reviews[0].Findings[0].Severity != severityBlocking || reviews[0].Findings[0].Demoted {
		t.Fatalf("posted %+v, want the blocking finding kept", reviews)
	}
}

// In a later round a blocking finding stands only if it carries an earlier
// finding or lies on a line the head added. The earlier review is of
// the commit before the head, which changes only a.go line 5. It rejects
// demoting by file, counting a context or deleted line as changed, approving
// while a blocking finding remains, and any dependence on the profile.
func TestLaterRoundBlockingFindings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		findings []Finding
		outcome  string
		demoted  []bool
	}{
		{"unchanged line without an earlier finding", []Finding{blockingAt("a.go", 9, groundRule, 0)}, outcomeApprove, []bool{true}},
		{"changed line", []Finding{blockingAt("a.go", 5, groundRule, 0)}, outcomeChanges, []bool{false}},
		{"unchanged line carrying an earlier finding", []Finding{blockingAt("a.go", 9, groundRule, 2)}, outcomeChanges, []bool{false}},
		{"one demoted, one kept", []Finding{blockingAt("a.go", 9, groundRule, 0), blockingAt("a.go", 5, groundRule, 0)}, outcomeChanges, []bool{true, false}},
		{"line next to the change", []Finding{blockingAt("a.go", 4, groundRule, 0)}, outcomeApprove, []bool{true}},
	} {
		for _, profile := range []string{"two/c/low", "one/a/high"} {
			t.Run(tc.name+" earlier by "+profile, func(t *testing.T) {
				h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeChanges, tc.findings...)}}
				f, head := reviewFixture(t, h, true, profile)
				if err := f.runReview(); err != nil {
					t.Fatal(err)
				}

				reviews := f.postedReviews()
				if len(reviews) != 2 {
					t.Fatalf("%d reviews posted, want the earlier one and this one", len(reviews))
				}
				got := reviews[1]
				if got.Head != head || got.Verdict != tc.outcome {
					t.Errorf("review of %s is %s, want %s of %s", got.Head, got.Verdict, tc.outcome, head)
				}
				var demoted []bool
				for _, fd := range got.Findings {
					demoted = append(demoted, fd.Demoted)
					if fd.Demoted != (fd.Severity == severityNit) {
						t.Errorf("finding %+v: demoted and nit disagree", fd)
					}
				}
				if !slices.Equal(demoted, tc.demoted) {
					t.Errorf("demoted = %v, want %v", demoted, tc.demoted)
				}
				body := f.state().Comments[70][1].Body
				if slices.Contains(tc.demoted, true) != strings.Contains(body, "as nits") {
					t.Errorf("comment does not say what it demoted:\n%s", body)
				}
				if attempts := f.reviewerAttempts(); len(attempts) != 1 || attempts[0].Outcome != tc.outcome {
					t.Errorf("ledger %+v, want one reviewer entry %s", attempts, tc.outcome)
				}
			})
		}
	}
}

// After a rebase the reviewer sees the zero-context diff that sets which
// lines can support new blocking findings. An ancestry check would hide it,
// and a context diff would report more of a.go as added than demotion uses.
func TestLaterRoundAfterRebaseSeesTheDiffThatDemotes(t *testing.T) {
	h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeChanges,
		blockingAt("a.go", 5, groundRule, 0), blockingAt("a.go", 9, groundRule, 0))}}
	f, reviewed := reviewFixture(t, h, false, "")
	r := f.repo
	// The earlier head must already be in the mirror when the branch moves.
	r.fetch()
	r.commit("main", map[string]string{"b.go": "package example\n"}, "main moves")
	branch := branchName(7)
	r.run(r.origin, "checkout", "-q", branch)
	r.run(r.origin, "rebase", "-q", "main")
	r.run(r.origin, "checkout", "-q", "main")

	lines := r.run(r.origin, "show", reviewed+":a.go") + "\n"
	fixed := strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)
	head := r.commit(branch, map[string]string{"a.go": fixed}, "fix")
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })
	f.seedReview(Review{
		Head: reviewed, Verdict: outcomeChanges, Profile: "one/a/high",
		Findings: []Finding{blockingAt("a.go", 2, groundRule, 0)},
	})

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	if len(h.specs) != 1 {
		t.Fatalf("%d reviewer runs, want 1", len(h.specs))
	}
	spec := h.specs[0]
	if !strings.Contains(spec.Brief, "/launch/changes.patch") {
		t.Error("review brief does not mention /launch/changes.patch")
	}
	diff, err := os.ReadFile(filepath.Join(spec.LaunchHostDir, "changes.patch"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[int]bool{"a.go": {5: true}, "b.go": {1: true}}
	if got := addedLines(string(diff)); !maps.EqualFunc(got, want, maps.Equal) {
		t.Errorf("added lines in the reviewer's patch = %v, want %v", got, want)
	}

	reviews := f.postedReviews()
	if len(reviews) != 2 || reviews[1].Head != head {
		t.Fatalf("posted reviews = %+v, want the earlier review and a review of %s", reviews, head)
	}
	findings := reviews[1].Findings
	if len(findings) != 2 {
		t.Fatalf("posted findings = %+v, want findings at a.go:5 and a.go:9", findings)
	}
	if got := findings[0]; got.Path != "a.go" || got.Line != 5 || got.Severity != severityBlocking || got.Demoted {
		t.Errorf("first finding = %+v, want a blocking finding at a.go:5", got)
	}
	if got := findings[1]; got.Path != "a.go" || got.Line != 9 || got.Severity != severityNit || !got.Demoted {
		t.Errorf("second finding = %+v, want a finding demoted to a nit at a.go:9", got)
	}
}

// Reject numbers past the complete earlier findings list and accept the
// blocker's number in that list, including the nit before it.
func TestCarriedFindingUsesItsNumberAmongAllFindings(t *testing.T) {
	h := &scriptedReviewer{results: []string{
		reviewResultJSON(outcomeChanges, blockingAt("a.go", 2, groundRule, 3)),
		reviewResultJSON(outcomeChanges, blockingAt("a.go", 2, groundRule, 2)),
	}}
	f, head := reviewFixture(t, h, true, "one/a/high")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || h.specs[1].Resume != "s1" || !strings.Contains(h.specs[1].Brief, "findings[0].carries") {
		t.Fatalf("want a repair turn naming findings[0].carries, got %+v", h.specs)
	}
	if brief := h.specs[0].Brief; !strings.Contains(brief, "[1] nit") || !strings.Contains(brief, "[2] blocking") {
		t.Errorf("brief did not number the nit first and blocker second:\n%s", brief)
	}
	reviews := f.postedReviews()
	if len(reviews) != 2 || reviews[1].Head != head || reviews[1].Verdict != outcomeChanges ||
		len(reviews[1].Findings) != 1 || reviews[1].Findings[0].Carries != 2 {
		t.Fatalf("want the new review to carry finding 2, got %+v", reviews)
	}
}

// Omitting the follow-up from the findings list renumbers the blocker. Showing
// only its title prevents copying the draft, and classifying it afresh loses
// its stored KindlingChange.
func TestLaterRoundCanReturnEarlierFollowUpUnchanged(t *testing.T) {
	d := leaseDraft()
	d.KindlingChange = true
	followUp := Finding{Severity: severityFollowUp, Body: d.Title, Draft: &d}
	h := &scriptedReviewer{results: []string{
		reviewResultJSON(outcomeChanges, blockingAt("a.go", 2, groundRule, 3), followUp),
	}}
	f, head := reviewFixture(t, h, true, "two/c/low",
		nitAt("a.go", 1), followUp, blockingAt("a.go", 2, groundRule, 0))
	f.s.config().Limits.ReviewFollowUps = 1
	f.s.config().Limits.FiledDrafts = 1

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 1 {
		t.Fatalf("%d reviewer runs, want 1", len(h.specs))
	}
	brief := h.specs[0].Brief
	if !strings.Contains(brief, "[2] follow-up: "+d.Title) || !strings.Contains(brief, "[3] blocking") {
		t.Errorf("brief did not number the follow-up second and the blocker third:\n%s", brief)
	}
	rendered, err := json.MarshalIndent(renderFollowUps([]draft{d}), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if want := "## Follow-ups of the earlier review\n\n```json\n" + string(rendered) + "\n```"; !strings.Contains(brief, want) {
		t.Errorf("brief did not show the earlier follow-up in the template's shape:\n%s", brief)
	}

	reviews := f.postedReviews()
	if len(reviews) != 2 || reviews[1].Head != head || reviews[1].Verdict != outcomeChanges {
		t.Fatalf("posted reviews = %+v, want the earlier review and changes requested on %s", reviews, head)
	}
	findings := reviews[1].Findings
	if len(findings) != 2 || findings[0].Severity != severityBlocking || findings[0].Carries != 3 {
		t.Fatalf("posted findings = %+v, want a blocker carrying finding 3 and a follow-up", findings)
	}
	if got := findings[1]; got.Severity != severityFollowUp || got.Draft == nil || !got.Draft.KindlingChange {
		t.Errorf("posted follow-up = %s, want a draft with KindlingChange set", mustJSON(got))
	}
}

// settle demotes nothing when the diff could not be read, which keeps the
// reviewer's verdict.
func TestSettleWithoutADiffDemotesNothing(t *testing.T) {
	earlier := &Review{Findings: []Finding{blockingAt("a.go", 1, groundRule, 0)}}
	got := settle(reviewerResult{Verdict: outcomeChanges, Findings: []Finding{blockingAt("a.go", 9, groundRule, 0)}}, earlier, nil)
	if got.Verdict != outcomeChanges || got.Findings[0].Demoted {
		t.Errorf("settled %+v, want it unchanged", got)
	}
}

// The added lines are the new side of each hunk: an omitted count is one line,
// a count of 0 is none, and a renamed file is read under its new name. It
// rejects off-by-one ranges and reading the old side.
func TestAddedLines(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/a.go b/a.go",
		"index 1..2 100644",
		"--- a/a.go",
		"+++ b/a.go",
		"@@ -3 +3 @@ func f() {",
		"-old",
		"+new",
		"@@ -7,2 +7,3 @@",
		"-x",
		"-y",
		"+++ b/not-a-file",
		"+q",
		"+r",
		"@@ -20,2 +22,0 @@",
		"-gone",
		"-gone",
		"diff --git a/old.go b/new.go",
		"similarity index 90%",
		"rename from old.go",
		"rename to new.go",
		"--- a/old.go",
		"+++ b/new.go",
		"@@ -1,5 +40,3 @@",
		"-a",
		"+b",
	}, "\n")

	want := map[string]map[int]bool{
		"a.go":   {3: true, 7: true, 8: true, 9: true},
		"new.go": {40: true, 41: true, 42: true},
	}
	got := addedLines(diff)
	if !maps.EqualFunc(got, want, maps.Equal) {
		t.Errorf("added = %v, want %v", got, want)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// followUpAt is a follow-up finding that files the draft.
func followUpAt(path string, line int, d draft) Finding {
	return Finding{Location: Location{Path: path, Line: line}, Severity: severityFollowUp, Ground: "none", Body: "worth doing: " + d.Title, Draft: &d}
}

func nitAt(path string, line int) Finding {
	return Finding{Location: Location{Path: path, Line: line}, Severity: severityNit, Body: "nit"}
}

// followUpReviewFixture is reviewFixture with the limits that filing follow-ups
// reads.
func followUpReviewFixture(t *testing.T, h *scriptedReviewer, earlier bool) (*fixture, string) {
	t.Helper()
	f, head := reviewFixture(t, h, earlier, "one/a/high")
	f.s.config().Limits.ReviewFollowUps = 3
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Issues = config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"}
	return f, head
}

// Reject dropping a finding's location or ground, failing to append the
// follow-up, or losing the blocking verdict when a follow-up is present.
func TestTemplatedReviewStoresFindingsAndFollowUps(t *testing.T) {
	d := leaseDraft()
	blocking, nit := blockingAt("a.go", 2, groundRule, 0), nitAt("a.go", 4)
	h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeChanges, blocking, nit, followUpAt("a.go", 3, d))}}
	f, head := followUpReviewFixture(t, h, false)

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Head != head || reviews[0].Verdict != outcomeChanges || reviews[0].Summary != "s" {
		t.Fatalf("posted reviews %+v, want one review asking for changes to %s", reviews, head)
	}
	d.Areas, d.After, d.BlockedBy, d.Blocks = []string{}, []int{}, []int{}, []int{}
	blocking.Body += "\n\n" + reviewEvidence
	nit.Body += "\n\n" + reviewEvidence
	want := []Finding{blocking, nit, {Severity: severityFollowUp, Body: d.Title, Draft: &d}}
	if got := reviews[0].Findings; !reflect.DeepEqual(got, want) {
		t.Errorf("recorded findings %s, want %s", mustJSON(got), mustJSON(want))
	}
	if attempts := f.reviewerAttempts(); len(attempts) != 1 || attempts[0].Outcome != outcomeChanges {
		t.Errorf("reviewer ledger entries %+v, want one changes", attempts)
	}
	if len(h.specs) != 1 || string(h.specs[0].ResultSchema) != string(reviewerTemplate.Schema()) {
		t.Error("want one review turn with the template's schema")
	}
	var comment string
	for _, c := range f.state().Comments[70] {
		comment = c.Body
	}
	if !strings.Contains(comment, "**follow-up**: "+d.Title) {
		t.Errorf("review comment does not show the follow-up title:\n%s", comment)
	}
}

// settle keeps the reviewer's verdict beside a blocking finding, never demotes a
// follow-up, and drops the draft of every other finding.
func TestSettleFollowUps(t *testing.T) {
	earlier := &Review{Findings: []Finding{blockingAt("a.go", 1, groundRule, 0)}}
	added := map[string]map[int]bool{"a.go": {5: true}}
	d := leaseDraft()

	t.Run("a blocking finding beside a follow-up keeps changes", func(t *testing.T) {
		got := settle(reviewerResult{Verdict: outcomeChanges, Findings: []Finding{blockingAt("a.go", 5, groundRule, 0), followUpAt("a.go", 9, d)}}, earlier, added)
		if got.Verdict != outcomeChanges || got.Findings[1].Draft == nil {
			t.Errorf("settled %+v, want changes with the follow-up kept", got)
		}
	})

	t.Run("a later round does not demote a follow-up on an unchanged line", func(t *testing.T) {
		got := settle(reviewerResult{Verdict: outcomeChanges, Findings: []Finding{followUpAt("a.go", 9, d)}}, earlier, added)
		if f := got.Findings[0]; f.Severity != severityFollowUp || f.Demoted || got.Verdict != outcomeApprove {
			t.Errorf("settled %+v, want a follow-up and an approval", got)
		}
	})

	t.Run("a draft on a blocking finding is dropped", func(t *testing.T) {
		b := blockingAt("a.go", 5, groundRule, 0)
		b.Draft = &d
		if got := settle(reviewerResult{Verdict: outcomeChanges, Findings: []Finding{b}}, earlier, added); got.Findings[0].Draft != nil {
			t.Errorf("settled %+v, want no draft on a blocking finding", got)
		}
	})
}

// A review over the cap, or one whose follow-up cannot be filed or repeats the
// key of an author's follow-up, gets the repair turn. It rejects truncating,
// accepting four, and finding the clash only at merge.
func TestReviewFollowUpsRefusedGoBackInTheTurn(t *testing.T) {
	extra := named(leaseDraft(), "extra-thing", "Extra")
	three := []Finding{followUpAt("a.go", 1, leaseDraft()), followUpAt("a.go", 2, tableDraft()), followUpAt("a.go", 3, budgetDraft())}
	four := append(slices.Clone(three), followUpAt("a.go", 4, extra))

	t.Run("over the cap", func(t *testing.T) {
		h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeApprove, four...), reviewResultJSON(outcomeApprove, three...)}}
		f, _ := followUpReviewFixture(t, h, false)

		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "the limit is 3") {
			t.Fatalf("%d runs; the repair brief must name the limit:\n%s", len(h.specs), h.specs[len(h.specs)-1].Brief)
		}
		if reviews := f.postedReviews(); len(reviews) != 1 || len(followUpDrafts(reviews[0].Findings)) != 3 {
			t.Errorf("posted reviews %+v, want one with three follow-ups", reviews)
		}
	})

	t.Run("a draft that cannot be filed", func(t *testing.T) {
		bad := leaseDraft()
		bad.Body = ""
		h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeApprove, followUpAt("a.go", 1, bad)), reviewResultJSON(outcomeApprove, followUpAt("a.go", 1, leaseDraft()))}}
		f, _ := followUpReviewFixture(t, h, false)

		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "follow_ups:") || !strings.Contains(h.specs[1].Brief, "body") {
			t.Errorf("%d runs; the repair brief must name the body", len(h.specs))
		}
		if reviews := f.postedReviews(); len(reviews) != 1 {
			t.Errorf("posted reviews %+v, want the repaired one", reviews)
		}
	})

	t.Run("the key of an author's follow-up", func(t *testing.T) {
		clash := followUpAt("a.go", 1, leaseDraft())
		h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeApprove, clash), reviewResultJSON(outcomeApprove, followUpAt("a.go", 1, tableDraft()))}}
		f, _ := followUpReviewFixture(t, h, false)
		started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
		f.record(Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "h0", Started: started})
		f.postDrafts(started, leaseDraft())

		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, `follow_ups: draft "lease-parser" reuses the key`) {
			t.Fatalf("%d runs; the repair brief must name the reused key", len(h.specs))
		}
		if !strings.Contains(h.specs[0].Brief, "Parse the lease file") {
			t.Errorf("the first brief does not list the author's follow-up:\n%s", h.specs[0].Brief)
		}
		if reviews := f.postedReviews(); len(reviews) != 1 || reviews[0].Findings[0].Draft.Key != "status-table" {
			t.Errorf("posted reviews %+v, want the repaired one", reviews)
		}
	})
}

// A spike reviewer cannot file a follow-up, and its repair path indexes only
// follow_ups even when a normal finding precedes it.
func TestSpikeReviewRefusesFollowUpsAtTheirPath(t *testing.T) {
	nit := nitAt("a.go", 1)
	h := &scriptedReviewer{results: []string{
		reviewResultJSON(outcomeApprove, nit, followUpAt("a.go", 2, leaseDraft())),
		reviewResultJSON(outcomeApprove, nit),
	}}
	f, _ := followUpReviewFixture(t, h, false)
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: f.s.config().Issues.SpikeLabel})
	})
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "follow_ups[0]: a spike's review") {
		t.Fatalf("want a repair turn naming follow_ups[0], got %+v", h.specs)
	}
	nit.Body += "\n\n" + reviewEvidence
	if reviews := f.postedReviews(); len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0] != nit {
		t.Fatalf("want only the repaired review with a nit, got %+v", reviews)
	}
}
