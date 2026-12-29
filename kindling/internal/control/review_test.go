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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws"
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
	unfinished []int    // streams that report usage and any result before their script blocks, with no end event
	reported   []int    // completed streams whose child has not exited yet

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
		if slices.Contains(h.unfinished, i) || slices.Contains(h.reported, i) {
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
	unfinished := slices.Contains(h.unfinished, run)
	if !unfinished || h.results[run] != "" {
		if err := emit(agent.Event{Kind: agent.EventResult, Result: []byte(h.results[run])}); err != nil {
			return err
		}
	}
	if unfinished {
		return nil
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

var reviewerTemplate = func() *roles.Template {
	tmpl, err := roles.Load("reviewer")
	if err != nil {
		panic(err)
	}
	return tmpl
}()

const reviewEvidence = "The cited line shows the behaviour."

// reviewResultJSON renders findings in the finder template's shape.
func reviewResultJSON(verdict string, findings ...Finding) string {
	entries := make([]templateFinding, 0, len(findings))
	for _, f := range findings {
		entry := templateFinding{
			At: f.Location, Question: reviewpolicy.Defect, Origin: reviewpolicy.Change, Trigger: reviewpolicy.Ordinary,
			Consequence: reviewpolicy.WrongResult, Effect: f.Body, OnMain: "The prior behaviour holds.",
			Elsewhere: []Location{}, Evidence: reviewEvidence, Title: "Address the finding",
			DoneWhen: "The cited case works.",
		}
		switch {
		case f.Severity == severityFollowUp:
			entry.Trigger = reviewpolicy.Coinciding
			entry.Title = f.Draft.Title
		case f.Severity == severityNit:
			entry.Consequence = reviewpolicy.Cosmetic
			line := fmt.Sprintf("line %d", f.Line)
			entry.Edit = []templateLineEdit{{At: f.Location, Text: &line, Replace: []string{fmt.Sprintf("Line %d", f.Line)}}}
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
	return mustJSON(templateReview{Summary: "s", Findings: entries, OpenDecision: openDecision})
}

var checkerTemplate = func() *roles.Template {
	tmpl, err := roles.Load("checker")
	if err != nil {
		panic(err)
	}
	return tmpl
}()

func checkResultJSON(checks ...templateCheck) string {
	return mustJSON(map[string][]templateCheck{"checks": checks})
}

// confirmReview gives each finding a check that confirms its reported facts.
func confirmReview(raw string) string {
	return checkResultJSON(reviewChecks(raw)...)
}

func reviewChecks(raw string) []templateCheck {
	var review templateReview
	if err := json.Unmarshal([]byte(raw), &review); err != nil {
		panic(err)
	}
	checks := make([]templateCheck, 0, len(review.Findings))
	for i, f := range review.Findings {
		checks = append(checks, templateCheck{
			Finding: strconv.Itoa(i + 1), Holds: "yes", Reason: "The code shows the behaviour.",
			Origin: f.Origin, Trigger: f.Trigger, Consequence: f.Consequence, Confirmed: f.Elsewhere,
		})
	}
	return checks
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
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "m", Family: "x", Price: agent.Price{Input: 1e6}}}
	f.fakeDelivery(h)

	r := f.repo
	r.Commit("main", map[string]string{"kindling/main.go": "package main\n"}, "kindling")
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
	reviewed := r.Commit("kindling/issue-7", map[string]string{"a.go": lines("line 5")}, "first")
	head := reviewed
	if earlier {
		head = r.Commit("kindling/issue-7", map[string]string{"a.go": lines("line five")}, "second")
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
	return runReviewJob(f.s, ctx, jobOf(o), o, "two/c/low", "two/c/low")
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
			results: []string{invalid, repaired, confirmReview(repaired)},
			usage: [][]agent.Usage{
				{{Input: 1}, {Model: "free", CacheRead: 9}, {Input: 3}},
				{{Input: 5}},
				{{Input: 2}},
			},
		}
		f, _ := reviewFixture(t, h, false, "")
		f.s.config().Models["two/free"] = config.Model{ID: "free"}
		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 3 || h.specs[0].Resume != "" || h.specs[1].Resume != "s1" || h.specs[2].Resume != "" {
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
		if len(attempts) != 1 || attempts[0].Outcome != outcomeChanges || attempts[0].Session != "s1" || attempts[0].CostIncomplete {
			t.Fatalf("reviewer ledger entries %+v, want one changes in s1 with complete cost", attempts)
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
		results: []string{invalid, repaired, repaired, confirmReview(repaired)},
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
	if err := s.start(ctx, o, action{kind: actReview}, "review", func(ctx context.Context, j *job) error {
		return runReviewJob(s, ctx, j, o, "two/c/low", "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "resumed repair child", func() bool {
		_, err := os.Stat(repairStarted)
		return err == nil
	})
	urgent := observed{issue: github.Issue{Number: 8}}
	releaseP0 := make(chan struct{})
	runP0 := func(ctx context.Context, _ *job) error {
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
	// Let the reviewer claim while issue 8 is still queued. The claim offers
	// the free slot to the waiting p0. After dequeueing, that offer would add
	// another entry, and this fixture has no reconcile loop to clear it so
	// the reviewer can get the slot.
	eventually(t, "interrupted reviewer to request its slot", func() bool {
		return s.claimCount() == 1
	})
	if n := nextPriorityIssue(t, ctx, s); n != 8 {
		t.Fatalf("next issue = %d, want 8", n)
	}
	if err := s.start(ctx, urgent, action{kind: actImplement}, "implement", runP0); err != nil {
		t.Fatal(err)
	}
	s.queue.done(8)
	close(releaseP0)
	s.jobs.Wait()

	if len(h.specs) != 4 {
		t.Fatalf("got %d launches, want initial review, resumed repair, fresh continuation and checker", len(h.specs))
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
	if len(h.specs) != 2 || slices.ContainsFunc(h.specs, func(spec agent.Spec) bool { return spec.Resume != "" }) {
		t.Fatalf("got %d launches, want two fresh finder runs and no checker", len(h.specs))
	}

	attempts := f.ledger()
	if len(attempts) != 2 || attempts[0].Role != config.RoleReviewer || attempts[1].Role != config.RoleReviewer ||
		attempts[0].Outcome != outcomeApprove || attempts[1].Outcome != outcomeApprove || len(f.postedReviews()) != 2 {
		t.Fatalf("want two approvals and no checker attempts, got %+v", attempts)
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
		t.Errorf("posted ledger comments = %q, want the two reviewer rows and a $9.00 total", ledgers)
	}
}

// A first review has no earlier review, so its blocking findings stay wherever
// they are. It rejects applying the later-round rule with no earlier review.
func TestFirstRoundBlockingFindingIsNotCapped(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundDoneWhen, 0))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, _ := reviewFixture(t, h, false, "")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Verdict != outcomeChanges || reviews[0].Findings[0].Severity != severityBlocking || reviews[0].Findings[0].Capped {
		t.Fatalf("posted %+v, want the blocking finding kept", reviews)
	}
}

// In a later round a blocking finding stands only if it carries an earlier
// block or lies on a line the head added. The earlier review is of
// the commit before the head, which changes only a.go line 5. It rejects
// capping by file, counting a context or deleted line as changed, approving
// while a blocking finding remains, and any dependence on the profile.
func TestLaterRoundBlockingFindings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		findings []Finding
		outcome  string
		capped   []bool
	}{
		{"unchanged line without an earlier finding", []Finding{blockingAt("a.go", 9, groundRule, 0)}, outcomeApprove, []bool{true}},
		{"changed line", []Finding{blockingAt("a.go", 5, groundRule, 0)}, outcomeChanges, []bool{false}},
		{"unchanged line carrying an earlier block", []Finding{blockingAt("a.go", 9, groundRule, 2)}, outcomeChanges, []bool{false}},
		{"one capped, one kept", []Finding{blockingAt("a.go", 9, groundRule, 0), blockingAt("a.go", 5, groundRule, 0)}, outcomeChanges, []bool{true, false}},
		{"line next to the change", []Finding{blockingAt("a.go", 4, groundRule, 0)}, outcomeApprove, []bool{true}},
	} {
		for _, profile := range []string{"two/c/low", "one/a/high"} {
			t.Run(tc.name+" earlier by "+profile, func(t *testing.T) {
				raw := reviewResultJSON(outcomeChanges, tc.findings...)
				h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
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
				var capped []bool
				for _, fd := range got.Findings {
					capped = append(capped, fd.Capped)
					if fd.Capped != (fd.Severity == severityFollowUp) {
						t.Errorf("finding %+v: capped and follow-up disagree", fd)
					}
				}
				if !slices.Equal(capped, tc.capped) {
					t.Errorf("capped = %v, want %v", capped, tc.capped)
				}
				body := f.state().Comments[70][1].Body
				if slices.Contains(tc.capped, true) != strings.Contains(body, "capped because") {
					t.Errorf("comment does not say what it capped:\n%s", body)
				}
				if attempts := f.reviewerAttempts(); len(attempts) != 1 || attempts[0].Outcome != tc.outcome {
					t.Errorf("ledger %+v, want one reviewer entry %s", attempts, tc.outcome)
				}
			})
		}
	}
}

// Reject promoting a capped follow-up when it is reported again after its
// approval has been carried over a rebase.
func TestLaterRoundCarriesCappedFollowUpAfterRebase(t *testing.T) {
	first := reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundRule, 0))
	repeated := reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundRule, 1))
	h := &scriptedReviewer{results: []string{first, confirmReview(first), repeated, confirmReview(repeated)}}
	f, head := reviewFixture(t, h, true, "two/c/low")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	approval := reviews[len(reviews)-1]
	if approval.Head != head || approval.Verdict != outcomeApprove || len(approval.Findings) != 1 ||
		approval.Findings[0].Disposition != reviewpolicy.FollowUp || !approval.Findings[0].Capped || approval.Findings[0].Draft == nil {
		t.Fatalf("first later review = %+v, want a capped follow-up with a draft", approval)
	}

	f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := runRebase(f.s, ctx, jobOf(o), o, action{}); err != nil {
		t.Fatal(err)
	}
	branch := branchName(7)
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+branch)
	reviews = f.postedReviews()
	carried := reviews[len(reviews)-1]
	if rebased == head || carried.Head != rebased || carried.Carried == nil ||
		carried.Verdict != outcomeApprove || !carried.Findings[0].Capped {
		t.Fatalf("rebased review = %+v, want the carried approval on a new head", carried)
	}
	lines := f.repo.Run(f.repo.Origin, "show", rebased+":a.go") + "\n"
	head = f.repo.Commit(branch, map[string]string{"a.go": strings.Replace(lines, "\nline five\n", "\nline FIVE\n", 1)}, "another change")
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews = f.postedReviews()
	got := reviews[len(reviews)-1]
	if got.Head != head || got.Verdict != outcomeApprove || len(got.Findings) != 1 {
		t.Fatalf("last review = %+v, want approval with the carried finding", got)
	}
	finding := got.Findings[0]
	if finding.Carries != 1 || finding.Disposition != reviewpolicy.FollowUp || !finding.Capped || finding.Draft == nil ||
		finding.Draft.Key != approval.Findings[0].Draft.Key {
		t.Errorf("last finding = %+v, want the capped follow-up and its draft", finding)
	}
}

// Reject capping an unchanged finding carrying a recorded block.
func TestLaterRoundCarriesRecordedBlock(t *testing.T) {
	prior := blockingAt("a.go", 9, groundRule, 0)
	prior.Disposition = reviewpolicy.Block
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundRule, 1))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, head := reviewFixture(t, h, true, "two/c/low", prior)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	got := reviews[len(reviews)-1]
	if got.Head != head || got.Verdict != outcomeChanges || len(got.Findings) != 1 ||
		got.Findings[0].Disposition != reviewpolicy.Block || got.Findings[0].Capped {
		t.Fatalf("last review = %+v, want an uncapped block", got)
	}
}

// After a rebase the reviewer sees the zero-context diff that sets which
// lines can support new blocking findings. An ancestry check would hide it,
// and a context diff would report more of a.go as added than the cap uses.
func TestLaterRoundAfterRebaseSeesTheDiffThatCaps(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 5, groundRule, 0), blockingAt("a.go", 9, groundRule, 0))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, reviewed := reviewFixture(t, h, false, "")
	r := f.repo
	// The earlier head must already be in the mirror when the branch moves.
	r.Fetch()
	r.Commit("main", map[string]string{"b.go": "package example\n"}, "main moves")
	branch := branchName(7)
	r.Run(r.Origin, "checkout", "-q", branch)
	r.Run(r.Origin, "rebase", "-q", "main")
	r.Run(r.Origin, "checkout", "-q", "main")

	lines := r.Run(r.Origin, "show", reviewed+":a.go") + "\n"
	fixed := strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)
	head := r.Commit(branch, map[string]string{"a.go": fixed}, "fix")
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })
	f.seedReview(Review{
		Head: reviewed, Verdict: outcomeChanges, Profile: "one/a/high",
		Findings: []Finding{blockingAt("a.go", 2, groundRule, 0)},
	})

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	if len(h.specs) != 2 {
		t.Fatalf("%d launches, want finder and checker", len(h.specs))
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
	if got := gitws.AddedLines(string(diff)); !maps.EqualFunc(got, want, maps.Equal) {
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
	if got := findings[0]; got.Path != "a.go" || got.Line != 5 || got.Severity != severityBlocking || got.Capped {
		t.Errorf("first finding = %+v, want a blocking finding at a.go:5", got)
	}
	if got := findings[1]; got.Path != "a.go" || got.Line != 9 || got.Severity != severityFollowUp || !got.Capped {
		t.Errorf("second finding = %+v, want a finding capped to a follow-up at a.go:9", got)
	}
}

// Reject numbers past the complete earlier findings list and accept the
// blocker's number in that list, including the nit before it.
func TestCarriedFindingUsesItsNumberAmongAllFindings(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 2, groundRule, 2))
	h := &scriptedReviewer{results: []string{
		reviewResultJSON(outcomeChanges, blockingAt("a.go", 2, groundRule, 3)), raw, confirmReview(raw),
	}}
	f, head := reviewFixture(t, h, true, "one/a/high")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 3 || h.specs[1].Resume != "s1" || !strings.Contains(h.specs[1].Brief, "findings[0].carries") {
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

// A later finder and checker see the same numbered earlier findings, including
// follow-ups, so the finder can carry them into the review that will be filed.
func TestLaterRoundCarriesEarlierFollowUp(t *testing.T) {
	d := leaseDraft()
	earlier := followUpAt("a.go", 3, d)
	earlier.Disposition = reviewpolicy.FollowUp
	earlier.Verified = &verifiedFinding{Trigger: reviewpolicy.Coinciding, Title: d.Title, DoneWhen: "Handle coinciding events."}
	followUp := earlier
	followUp.Carries = 1
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 2, groundRule, 3), followUp)
	// The earlier review's [1] is a follow-up, while current finding 1
	// blocks. A duplicate citing 1 cannot suppress current finding 2.
	duplicate := "1"
	checks := reviewChecks(raw)
	checks[1].Duplicate = &duplicate
	h := &scriptedReviewer{results: []string{raw, checkResultJSON(checks...)}}
	f, head := reviewFixture(t, h, true, "two/c/low",
		earlier, nitAt("a.go", 1), blockingAt("a.go", 2, groundRule, 0))

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 {
		t.Fatalf("%d launches, want finder and checker", len(h.specs))
	}
	for _, spec := range h.specs {
		if !strings.Contains(spec.Brief, "[1] follow-up") || !strings.Contains(spec.Brief, "[3] blocking") ||
			!strings.Contains(spec.Brief, d.Title) || !strings.Contains(spec.Brief, "Handle coinciding events.") {
			t.Errorf("brief lost earlier findings or their numbering:\n%s", spec.Brief)
		}
	}
	briefHas(t, h.specs[1].Brief, []string{"Use these numbers only to interpret `carries`", "Use the numbers below for `finding` and for numeric `duplicate`"}, nil)
	reviews := f.postedReviews()
	if len(reviews) != 2 || reviews[1].Head != head || reviews[1].Verdict != outcomeChanges {
		t.Fatalf("posted reviews = %+v, want the earlier review and changes requested on %s", reviews, head)
	}
	findings := reviews[1].Findings
	if len(findings) != 2 || findings[0].Carries != 3 || findings[1].Carries != 1 || findings[1].Draft == nil {
		t.Errorf("posted findings = %+v, want a blocker carrying finding 3 and a follow-up carrying finding 1", findings)
	}
}

// Losing the diff must not cap a verified block.
func TestLaterRoundWithoutADiffCapsNothing(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundRule, 0))
	earlier := &Review{}
	result, problems := decodeReviewer(reviewerTemplate, []byte(raw), reviewContext(earlier))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	c := reviewContext(earlier)
	c.Elsewhere = append(c.Elsewhere, nil)
	checks, problems := decodeChecker(checkerTemplate, []byte(confirmReview(raw)), c)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	got := judgeReview(result, checks, earlier, nil, true, nil)
	if got.Verdict != outcomeChanges || got.Findings[0].Capped {
		t.Errorf("judged %+v, want the block kept", got)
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
	got := gitws.AddedLines(diff)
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

// Deciding before verification would block on the finder's ordinary trigger,
// including on a line the fix added. Keeping a refuted finding would also block.
func TestReviewUsesVerifiedFindings(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 5, groundRegression, 0))
	for _, tc := range []struct {
		name, checks string
		later        bool
		refuted      bool
	}{
		{name: "corrected trigger", checks: strings.Replace(confirmReview(raw), `"ordinary"`, `"coinciding"`, 1)},
		{name: "corrected trigger on a fix line", checks: strings.Replace(confirmReview(raw), `"ordinary"`, `"coinciding"`, 1), later: true},
		{name: "refuted", checks: `{"checks":[{"finding":"1","holds":"no","reason":"The branch is unreachable.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}]}`, refuted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scriptedReviewer{results: []string{raw, tc.checks}}
			f, head := reviewFixture(t, h, tc.later, "two/c/low")
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			reviews := f.postedReviews()
			if len(reviews) == 0 || reviews[len(reviews)-1].Verdict != outcomeApprove {
				t.Fatalf("reviews %+v, want an approval", reviews)
			}
			r := reviews[len(reviews)-1]
			comment := renderReview(r)
			if len(h.specs) != 2 || h.specs[1].Web || string(h.specs[1].ResultSchema) != string(checkerTemplate.Schema()) ||
				!strings.Contains(h.specs[1].Brief, "Finding 1") || !strings.Contains(h.specs[1].Brief, "a.go") {
				t.Fatalf("want the checker brief and result schema with web disabled after the finder, got %d launches", len(h.specs))
			}
			if tc.later {
				patch, err := os.ReadFile(filepath.Join(h.specs[1].LaunchHostDir, "changes.patch"))
				if err != nil || !gitws.AddedLines(string(patch))["a.go"][5] {
					t.Fatalf("checker did not see the fix line: %s, %v", patch, err)
				}
			}
			f.record(doneRow(config.RoleImplementer, withHead(head)))
			f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
			f.must()
			if tc.refuted {
				if len(f.created()) != 0 || len(r.Findings) != 0 || len(r.Refuted) != 1 || r.Refuted[0].Path != "a.go" ||
					!strings.Contains(comment, "did not hold") || !strings.Contains(comment, "The branch is unreachable.") {
					t.Fatalf("review kept a refuted finding or dropped its reason: %s", comment)
				}
				return
			}
			if len(f.created()) != 1 || len(r.Findings) != 1 || len(followUpDrafts(r.Findings)) != 1 {
				t.Fatalf("want one finding with a draft, got %+v", r.Findings)
			}
			got := r.Findings[0]
			if got.Disposition != reviewpolicy.FollowUp || got.Capped || got.Verified == nil || got.Verified.Trigger != reviewpolicy.Coinciding ||
				!strings.Contains(comment, "**follow-up**") {
				t.Errorf("want a follow-up on verified coinciding events: %+v\n%s", got, comment)
			}
		})
	}
}

// A partial or unknown check cannot decide any finding. The checker gets one
// turn in its own session to repair it, and a second refusal leaves no review.
func TestCheckerRefusalGetsOneRepair(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 1, groundRule, 0), blockingAt("a.go", 2, groundRule, 0))
	good := confirmReview(raw)
	var result struct{ Checks []templateCheck }
	if err := json.Unmarshal([]byte(good), &result); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, bad, problem string
	}{
		{name: "missing", bad: checkResultJSON(result.Checks[0]), problem: "missing check for finding 2"},
		{name: "unknown", bad: strings.Replace(good, `"finding":"2"`, `"finding":"9"`, 1), problem: "checks[1].finding"},
	} {
		for _, repair := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/repaired=%t", tc.name, repair), func(t *testing.T) {
				corrected := tc.bad
				if repair {
					corrected = good
				}
				h := &scriptedReviewer{results: []string{raw, tc.bad, corrected}}
				f, _ := reviewFixture(t, h, false, "")
				if err := f.runReview(); err != nil {
					t.Fatal(err)
				}
				if len(h.specs) != 3 || h.specs[1].Resume != "" || h.specs[2].Resume != "s1" ||
					!strings.Contains(h.specs[2].Brief, tc.problem) {
					t.Fatalf("want one same-session checker repair naming %q, got %d launches", tc.problem, len(h.specs))
				}
				attempts, reviews := f.ledger(), f.postedReviews()
				if len(attempts) != 2 || attempts[0].Role != config.RoleReviewer || attempts[1].Role != config.RoleChecker {
					t.Fatalf("want finder then checker in the ledger, got %+v", attempts)
				}
				if repair {
					if len(reviews) != 1 || reviews[0].Verdict != outcomeChanges || attempts[1].Outcome != outcomeVerified {
						t.Errorf("repaired checks gave reviews %+v and attempts %+v", reviews, attempts)
					}
				} else if len(reviews) != 0 || attempts[0].Outcome != outcomeFailed || attempts[0].Detail != "checker failed" ||
					attempts[1].Outcome != outcomeFailed || !attempts[1].Refused || !strings.Contains(attempts[1].Detail, tc.problem) {
					t.Errorf("a second refusal gave reviews %+v and attempts %+v", reviews, attempts)
				} else if next := f.next(); next.kind != actReview {
					t.Errorf("one failed checker attempt leads to %s (%s), want a new review", next.kind, next.reason)
				}
			})
		}
	}
}

// A 121-character reason must trigger a field-specific repair with the same
// instructions, and the corrected result must be recorded as verified.
func TestCheckerOverlongReasonRepairs(t *testing.T) {
	const (
		limitInstruction  = "one line of at most 120 characters"
		repairInstruction = "rewrite that reason as a shorter causal clause"
	)
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 1, groundRule, 0))
	checks := reviewChecks(raw)
	checks[0].Reason = strings.Repeat("a", 121)
	overlong := checkResultJSON(checks...)
	checks[0].Reason = "The retry loop keeps the old backoff after success."
	h := &scriptedReviewer{results: []string{raw, overlong, checkResultJSON(checks...)}}
	f, _ := reviewFixture(t, h, false, "")
	cfg := f.s.config()
	if cfg.Instructions == nil {
		cfg.Instructions = make(map[string]string)
	}
	cfg.Instructions[config.RoleChecker] = checkerTemplate.CommonBody + "\n\n" + checkerTemplate.Body

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 3 {
		t.Fatalf("got %d launches, want finder, checker and repair", len(h.specs))
	}
	if h.specs[1].Resume != "" || h.specs[2].Resume != "s1" {
		t.Errorf("checker and repair resume sessions = %q and %q, want fresh checker and repair in s1", h.specs[1].Resume, h.specs[2].Resume)
	}
	for i := 1; i <= 2; i++ {
		for _, phrase := range []string{limitInstruction, repairInstruction} {
			if !strings.Contains(h.specs[i].Instructions, phrase) {
				t.Errorf("launch %d instructions missing %q", i, phrase)
			}
		}
	}
	if brief := h.specs[2].Brief; !strings.Contains(brief, "checks[0].reason") || !strings.Contains(brief, "120") {
		t.Errorf("repair brief did not identify checks[0].reason and its 120-character limit: %s", brief)
	}
	attempts, reviews := f.ledger(), f.postedReviews()
	if len(attempts) != 2 || attempts[1].Role != config.RoleChecker || attempts[1].Outcome != outcomeVerified {
		t.Errorf("want a verified checker attempt after the finder, got %+v", attempts)
	}
	if len(reviews) != 1 || reviews[0].Verdict != outcomeChanges {
		t.Errorf("want one review requesting changes, got %+v", reviews)
	}
}

// A 121-character Done-when must trigger a field-specific finder repair with
// concise-writing guidance, and only the corrected finding reaches the checker.
func TestFinderOverlongDoneWhenRepairs(t *testing.T) {
	const (
		limitInstruction  = "one line of at most 120 characters"
		repairInstruction = "rewrite that field well under the limit"
		criterion         = "A successful retry resets the backoff to its initial value."
	)
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 1, groundRule, 0))
	longCriterion := strings.Repeat("a", 121)
	overlong := strings.Replace(raw, "The cited case works.", longCriterion, 1)
	corrected := strings.Replace(raw, "The cited case works.", criterion, 1)
	h := &scriptedReviewer{results: []string{overlong, corrected, confirmReview(corrected)}}
	f, _ := reviewFixture(t, h, false, "")
	cfg := f.s.config()
	if cfg.Instructions == nil {
		cfg.Instructions = make(map[string]string)
	}
	cfg.Instructions[config.RoleReviewer] = reviewerTemplate.CommonBody + "\n\n" + reviewerTemplate.Body

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 3 {
		t.Fatalf("got %d launches, want finder, repair and checker", len(h.specs))
	}
	if h.specs[1].Resume != "s1" || h.specs[2].Resume != "" {
		t.Errorf("repair and checker resume sessions = %q and %q, want repair in s1 and fresh checker", h.specs[1].Resume, h.specs[2].Resume)
	}
	for i := 0; i <= 1; i++ {
		for _, phrase := range []string{limitInstruction, repairInstruction} {
			if !strings.Contains(h.specs[i].Instructions, phrase) {
				t.Errorf("launch %d instructions missing %q", i, phrase)
			}
		}
	}
	if brief := h.specs[1].Brief; !strings.Contains(brief, "findings[0].done_when") || !strings.Contains(brief, "120") {
		t.Errorf("repair brief did not identify findings[0].done_when and its 120-character limit: %s", brief)
	}
	if brief := h.specs[2].Brief; !strings.Contains(brief, criterion) || strings.Contains(brief, longCriterion) {
		t.Errorf("checker brief did not carry only the corrected criterion: %s", brief)
	}
	attempts, reviews := f.ledger(), f.postedReviews()
	if len(attempts) != 2 || attempts[0].Role != config.RoleReviewer || attempts[1].Role != config.RoleChecker || attempts[1].Outcome != outcomeVerified {
		t.Errorf("want a verified checker attempt after the finder, got %+v", attempts)
	}
	if len(reviews) != 1 || reviews[0].Verdict != outcomeChanges {
		t.Errorf("want one review requesting changes, got %+v", reviews)
	}
}

// Startup settles both checkpoints from an interrupted review. Counting them
// separately would exhaust the allowance after one crash.
func TestInterruptedCheckerLeavesOneReviewFailure(t *testing.T) {
	f, head := reviewFixture(t, &scriptedReviewer{}, false, "")
	for crash := range 2 {
		started := time.Now()
		for i, role := range []string{config.RoleReviewer, config.RoleChecker} {
			if err := f.s.store.saveRunning(7, attemptRow(role, withHead(head), withStarted(started.Add(time.Duration(i)*time.Second)))); err != nil {
				t.Fatal(err)
			}
		}
		f.reopenStore()
		if n, _ := f.document().Ledger.trailingHarnessFailures(); n != crash+1 {
			t.Fatalf("after %d crashes, counted %d failed reviews", crash+1, n)
		}
		if crash == 0 {
			requireNext(t, f, actReview)
		}
	}
	requireNext(t, f, actEscalate)
}

// Per-finding checks run before verification, even on a finding that would
// block. An unfileable draft gets the finder a repair turn.
func TestFindingDraftRefusalGetsFinderRepair(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 1, groundRule, 0))
	for _, tc := range []struct {
		name, invalid, problem string
	}{
		{"title", strings.Replace(raw, "Address the finding", " ", 1), "title"},
		{"done when", strings.Replace(raw, "The cited case works.", " ", 1), "done_when"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scriptedReviewer{results: []string{tc.invalid, raw, confirmReview(raw)}}
			f, _ := reviewFixture(t, h, false, "")
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 3 || h.specs[1].Resume != "s1" || !strings.Contains(h.specs[1].Brief, tc.problem) ||
				!strings.Contains(h.specs[1].Brief, "findings[0]") || len(f.postedReviews()) != 1 {
				t.Fatalf("want one finder repair naming %q before a recorded review, got %d launches", tc.problem, len(h.specs))
			}
		})
	}
}

// A spike review can verify a follow-up finding without creating a draft.
func TestSpikeReviewDoesNotDraftFollowUpFindings(t *testing.T) {
	raw := reviewResultJSON(outcomeApprove, followUpAt("a.go", 2, leaseDraft()))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Issues.SpikeLabel = "kind/spike"
	f.add(github.Issue{Number: 10, Title: "Release image"})
	f.add(github.Issue{Number: 11, Title: "Publish cache metrics"})
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/spike"})
		st.Edges = map[int][]int{10: {7}, 11: {7}}
	})
	followUps := spikeFollowups()
	followUps[1].After = []int{1}
	investigation := doneRow(config.RoleInvestigator, withHead(head))
	investigation.Answer = "The experiment established the limit."
	investigation.Followups = followUps
	investigation.Dependants = []int{10}
	f.record(investigation)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 {
		t.Fatalf("want a finder and checker turn, got %d launches", len(h.specs))
	}
	for _, want := range []string{
		"The experiment established the limit.", followUps[0].Body, followUps[1].Body,
		"Blocks: [10]. After: [].", "Blocks: []. After: [1].",
		"#11 Publish cache metrics (linked after the report was briefed)",
	} {
		if !strings.Contains(h.specs[1].Brief, want) {
			t.Errorf("checker brief lacks investigation evidence %q", want)
		}
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0].Disposition != reviewpolicy.FollowUp ||
		len(followUpDrafts(reviews[0].Findings)) != 0 {
		t.Fatalf("want one follow-up finding without a draft: %+v", reviews)
	}
}

// An unchanged plan's draft cannot suppress a finding, and a collision with
// the writer's key is resolved by Kindling without a finder repair.
func TestReviewDuplicateAndGeneratedKeyUseTheMergedWritersDrafts(t *testing.T) {
	raw := reviewResultJSON(outcomeApprove, followUpAt("a.go", 1, tableDraft()))
	checks := reviewChecks(raw)
	planOnly := "plan-only"
	checks[0].Duplicate = &planOnly
	h := &scriptedReviewer{results: []string{raw, checkResultJSON(checks...), confirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	started := time.Now()
	unchanged := started.Add(time.Second)
	f.record(
		doneRow(config.RoleImplementer, withHead(head), withStarted(started)),
		doneRow(config.RoleImplementer, withHead(head), withStarted(unchanged), func(a *Attempt) { a.Unchanged = true }),
	)
	f.postDrafts(started, named(leaseDraft(), "review-finding-1", leaseDraft().Title))
	f.postDrafts(unchanged, named(budgetDraft(), planOnly, budgetDraft().Title))

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 3 || h.specs[1].Resume != "" || h.specs[2].Resume != "s1" ||
		!strings.Contains(h.specs[1].Brief, "review-finding-1") || strings.Contains(h.specs[1].Brief, planOnly) ||
		!strings.Contains(h.specs[2].Brief, "checks[0].duplicate") {
		t.Fatal("only the checker should repair the citation, using the writer's filing drafts")
	}
	f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
	f.must()
	filed := f.created()
	if len(filed) != 2 || filed[0].Title != leaseDraft().Title || filed[1].Title != tableDraft().Title {
		t.Fatalf("want the writer's draft and the verified finding, got %+v", filed)
	}
	origin, err := f.s.originOf(filed[1])
	if err != nil || origin == nil || origin.Key != "review-finding-1-2" {
		t.Errorf("want a distinct generated origin key, got %+v, %v", origin, err)
	}
	author, err := f.s.store.load(filed[0].Number)
	if err != nil || len(author.FiledReviewFollowUps) != 0 {
		t.Fatalf("the author's review-like key got review provenance: %+v, %v", author.FiledReviewFollowUps, err)
	}
	record := f.filedReviewFollowUp(filed[1].Number)
	if record.Key != "review-finding-1-2" || record.Origin.Finding != 1 || record.Exclusion != "" {
		t.Fatalf("the renamed key lost its review finding: %+v", record)
	}
}

func trialReviewFinding() (finderFinding, findingCheck) {
	f := finderFinding{
		templateFinding: templateFinding{
			At: Location{Path: "lease.go", Line: 7}, Title: "Refresh the expired runner lease",
			Effect: "The runner stops polling after expiry.", Evidence: "The expired branch exits the poll loop.",
			DoneWhen: "The runner polls again after an expired lease.",
		},
		Facts: reviewpolicy.Facts{Question: reviewpolicy.Defect},
	}
	c := findingCheck{
		Holds: true,
		Check: reviewpolicy.Check{Origin: reviewpolicy.Change, Trigger: reviewpolicy.Coinciding, Consequence: reviewpolicy.WrongResult},
	}
	return f, c
}

// Drafting every verified finding as a task is insufficient evidence that it
// was an ordinary, single-site follow-up with all the finding text intact.
func TestStoredReviewFollowUpProvenance(t *testing.T) {
	site, err := field.NewLocation("lease_test.go", 3, func(string) (int, bool) { return 10, true })
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, exclusion string
		additionalSites int
	}{
		{name: "intact"},
		{name: "grouped", exclusion: "grouped-findings"},
		{name: "architectural with an additional site", exclusion: "architectural-finding", additionalSites: 1},
		{name: "capped blocker", exclusion: "capped-blocker"},
		{name: "risky review", exclusion: "risky-review"},
		{name: "non-ordinary source review", exclusion: "non-ordinary-review"},
		{name: "truncated evidence", exclusion: "truncated-finding-text"},
		{name: "missing effect", exclusion: "missing-finding-text"},
		{name: "missing evidence", exclusion: "missing-finding-text"},
		{name: "missing criteria", exclusion: "missing-finding-text"},
		{name: "legacy review", exclusion: "missing-review-provenance"},
		{name: "legacy draft", exclusion: "missing-review-provenance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding, check := trialReviewFinding()
			var earlier *Review
			switch tc.name {
			case "architectural with an additional site":
				check.Confirmed = []field.Location{site}
			case "capped blocker":
				check.Trigger = reviewpolicy.Ordinary
				earlier = &Review{}
			case "truncated evidence":
				finding.Evidence = strings.Repeat("e", maxDraftBody)
			case "missing effect":
				finding.Effect = " "
			case "missing evidence":
				finding.Evidence = ""
			case "missing criteria":
				finding.DoneWhen = ""
			}
			findings, checks := []finderFinding{finding}, []findingCheck{check}
			if tc.name == "grouped" {
				finding.At.Line++
				checks[0].Group, check.Group = "lease expiry", "lease expiry"
				findings, checks = append(findings, finding), append(checks, check)
			}
			r := judgeReview(reviewerResult{Findings: findings}, checks, earlier, map[string]map[int]bool{}, true, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			switch tc.name {
			case "risky review":
				r.ReviewerRole, r.Risky = config.RoleRiskyReviewer, true
			case "non-ordinary source review":
				r.ReviewerRole = config.RoleDesignReviewer
			case "legacy review":
				r.ReviewerRole = ""
			case "legacy draft":
				r.Findings[0].DraftEvidence = nil
			}

			f := newMergedReviewFiling(t, r)
			f.reopenStore()
			f.must()
			filed := f.created()
			if len(filed) != 1 || f.state().Issue.State != "closed" || filed[0].HasLabel(labelNoPlan) {
				t.Fatalf("expected normal filing and closure, got %+v", filed)
			}
			got := f.filedReviewFollowUp(filed[0].Number)
			if got.SourcePR != 70 || got.Origin.Head != r.Head || got.Origin.Round != 1 || got.Origin.Finding != 1 ||
				got.Origin.At != findings[0].At || got.Origin.AdditionalSites != tc.additionalSites || got.Exclusion != tc.exclusion ||
				got.Revision != reviewIssueRevision(filed[0].Title, filed[0].Body) {
				t.Fatalf("filed provenance = %+v, want exclusion %q and %d additional sites", got, tc.exclusion, tc.additionalSites)
			}
			if tc.exclusion == "" {
				for _, want := range []string{finding.Effect, finding.Evidence, finding.DoneWhen} {
					if !strings.Contains(filed[0].Body, want) {
						t.Errorf("eligible issue lost %q", want)
					}
				}
			}
		})
	}
}

// A representative draft can have one rendered finding and still cover other
// verified findings. Counting only the rendered findings admits that draft.
func TestCoveredReviewFindingsExcludeTheFiledFollowUp(t *testing.T) {
	confirmed, err := field.NewLocation("lease_test.go", 3, func(string) (int, bool) { return 10, true })
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"ordinary", "capped", "architectural", "transitive", "same site"} {
		t.Run(mode, func(t *testing.T) {
			finding, check := trialReviewFinding()
			duplicate, duplicateCheck := finding, check
			if mode != "same site" {
				duplicate.At.Line++
			}
			duplicateCheck.Duplicate = "1"
			wantSites := []Location{duplicate.At}
			var earlier *Review
			switch mode {
			case "capped":
				duplicateCheck.Trigger = reviewpolicy.Ordinary
				earlier = &Review{}
			case "architectural":
				duplicateCheck.Confirmed = []field.Location{confirmed}
				wantSites = append(wantSites, Location{Path: confirmed.Path(), Line: confirmed.Line()})
			}
			findings, checks := []finderFinding{finding, duplicate}, []findingCheck{check, duplicateCheck}
			if mode == "transitive" {
				duplicate.At.Line++
				duplicateCheck.Duplicate = "2"
				findings, checks = append(findings, duplicate), append(checks, duplicateCheck)
				wantSites = append(wantSites, duplicate.At)
			}
			r := judgeReview(reviewerResult{Findings: findings}, checks, earlier, map[string]map[int]bool{}, true, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			f.reopenStore()
			f.must()
			filed := f.created()
			if len(filed) != 1 || r.Verdict != outcomeApprove {
				t.Fatalf("expected one filed draft and approval, got %d issues and %s", len(filed), r.Verdict)
			}
			got := f.filedReviewFollowUp(filed[0].Number)
			wantAdditionalSites := len(wantSites)
			if mode == "same site" {
				wantAdditionalSites = 0
			}
			if got.Exclusion != "covered-findings" || got.Origin.At != finding.At || got.Origin.AdditionalSites != wantAdditionalSites ||
				!slices.Equal(got.Origin.CoveredSites, wantSites) {
				t.Fatalf("filed provenance = %+v, want covered-findings with sites %v and %d additional sites", got, wantSites, wantAdditionalSites)
			}
		})
	}
}

// Oversized evidence must leave space for all group members' criteria and
// sites. An existing issue standing for the draft must also get those sites.
func TestGroupedReviewDraftFitsFilingAndNamesSitesOnMatches(t *testing.T) {
	var members []draftFinding
	for i := 1; i <= 9; i++ {
		members = append(members, draftFinding{
			number: i,
			finding: templateFinding{
				At:       Location{Path: "primary.go", Line: i},
				Title:    "Repair lease failure",
				DoneWhen: fmt.Sprintf("Lease case %d succeeds.", i),
				Effect:   strings.Repeat("e", 4000),
				Evidence: strings.Repeat("v", 4000),
			},
			elsewhere: []Location{{Path: "confirmed.go", Line: i}},
		})
	}
	d, _ := findingDraft(members...)
	for _, match := range []bool{false, true} {
		t.Run(fmt.Sprintf("match=%t", match), func(t *testing.T) {
			f := newFiling(t)
			if match {
				f.add(github.Issue{Number: 50, Title: d.Title, Body: strings.ReplaceAll(d.Body, ", confirmed.go:", ", existing.go:")})
			}
			stood := f.mustFile(d)[0]
			body := stood.Issue.Body
			if match {
				comments := f.commentsOn(50, markerPrefix(kindDraft))
				if len(comments) != 1 {
					t.Fatalf("want one match comment, got %d", len(comments))
				}
				body = comments[0]
			}
			if stood.Matched != match || len(body) > maxCommentBody || strings.Count(body, doneWhenHeading) != 1 {
				t.Fatalf("match=%t, body size=%d, Done-when headings=%d", stood.Matched, len(body), strings.Count(body, doneWhenHeading))
			}
			for i := 1; i <= 9; i++ {
				for _, want := range []string{fmt.Sprintf("primary.go:%d", i), fmt.Sprintf("confirmed.go:%d", i), fmt.Sprintf("Lease case %d succeeds.", i)} {
					if !strings.Contains(body, want) {
						t.Errorf("filing dropped %q", want)
					}
				}
			}
		})
	}
}

// Publication used to clip the last refutations when the review filled the
// display. Every checker reason must survive the actual comment limit.
func TestPublishedReviewRetainsEveryRefutation(t *testing.T) {
	r := reviewWithLongRefutations()
	comment := (display{Body: renderReview(r), Marker: keyMarker(kindReview, "test")}).text()
	if len(comment) > maxCommentBody || strings.Count(comment, "**Reason:**") != len(r.Refuted) {
		t.Fatalf("comment is %d bytes and contains %d reasons", len(comment), strings.Count(comment, "**Reason:**"))
	}
	for _, finding := range r.Refuted {
		if !strings.Contains(comment, finding.Reason) {
			t.Errorf("comment lost reason %q", finding.Reason)
		}
	}
}

// Full bodies or a fixed allowance can crowd out locations. The body budget
// also needs to leave room for the checker reasons in a full review.
func TestPublishedReviewRetainsEveryDroppedNit(t *testing.T) {
	review := reviewWithLongRefutations()
	review.Nits = reviewNits{Status: nitDropped, Reason: "Required CI failed on the nit edit in lint."}
	for _, refuted := range review.Refuted {
		review.Findings = append(review.Findings, Finding{
			Path:        refuted.Path,
			Line:        refuted.Line,
			Body:        strings.Repeat("文", 8000),
			Disposition: reviewpolicy.Nit,
		})
	}
	for _, carried := range []bool{false, true} {
		t.Run(fmt.Sprintf("carried=%t", carried), func(t *testing.T) {
			r := review
			if carried {
				r.Carried = &carriedReview{From: "previous", Note: "Restored the approved head.", Origin: "original"}
			}
			comment := (display{Body: renderReview(r), Marker: keyMarker(kindReview, "test")}).text()
			if len(comment) > maxCommentBody || !utf8.ValidString(comment) {
				t.Fatalf("comment is %d bytes with UTF-8 validity %t", len(comment), utf8.ValidString(comment))
			}
			if !strings.Contains(comment, r.Nits.Reason) {
				t.Errorf("comment lost drop reason %q", r.Nits.Reason)
			}
			for _, finding := range r.Findings {
				location := fmt.Sprintf("\n- `%s…:%d`\n", finding.Path[:512], finding.Line)
				if !strings.Contains(comment, location) {
					t.Errorf("dropped-nit section lost location on line %d", finding.Line)
				}
			}
			if !carried {
				for _, finding := range r.Refuted {
					if !strings.Contains(comment, finding.Reason) {
						t.Errorf("comment lost refutation reason %q", finding.Reason)
					}
				}
			}
		})
	}
}

func reviewWithLongRefutations() Review {
	r := Review{Summary: strings.Repeat("é", 2000)}
	for i := 1; i <= 30; i++ {
		r.Refuted = append(r.Refuted, refutedFinding{
			Location: Location{Path: strings.Repeat("directory/", 84) + "file.go", Line: i},
			Body:     strings.Repeat("文", 4000),
			Reason:   fmt.Sprintf("The cited branch cannot reach operation %d.", i),
		})
	}
	return r
}

// These checks reject a batch cap, filing each finding separately, filing a
// duplicate, omitting a confirmed site or copying an unconfirmed site.
func TestReviewFilesGroupedFollowUpsWithoutACap(t *testing.T) {
	var reported []templateFinding
	var checks []templateCheck
	group, duplicate := "wider failure", "1"
	for i := 1; i <= 6; i++ {
		f := templateFinding{
			At: Location{Path: "a.go", Line: i}, Question: reviewpolicy.Defect, Origin: reviewpolicy.Change,
			Trigger: reviewpolicy.Ordinary, Consequence: reviewpolicy.WrongResult, Elsewhere: []Location{},
			Title: fmt.Sprintf("Correct review case %d", i), DoneWhen: fmt.Sprintf("Review case %d works.", i),
			Effect: fmt.Sprintf("Case %d fails.", i), Evidence: reviewEvidence, OnMain: "The prior behaviour holds.",
		}
		check := templateCheck{
			Finding: strconv.Itoa(i), Holds: "yes", Reason: "The code shows the behaviour.",
			Origin: reviewpolicy.Change, Trigger: reviewpolicy.Coinciding, Consequence: reviewpolicy.WrongResult,
			Confirmed: []Location{},
		}
		switch i {
		case 1:
			site := Location{Path: "kindling/confirmed.go", Line: 7}
			f.Elsewhere = []Location{site, {Path: "unconfirmed.go", Line: 8}}
			check.Confirmed, check.Group = []Location{site}, &group
		case 2:
			check.Group = &group
		case 3:
			check.Duplicate = &duplicate
		}
		reported = append(reported, f)
		checks = append(checks, check)
	}
	slices.Reverse(checks) // The first member and its key follow finder order.
	raw := mustJSON(templateReview{Summary: "The review.", Findings: reported})
	h := &scriptedReviewer{results: []string{raw, checkResultJSON(checks...)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Limits.FiledDrafts = 4
	f.record(doneRow(config.RoleImplementer, withHead(head)))
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Verdict != outcomeApprove || len(reviews[0].Findings) != 6 ||
		reviews[0].Findings[0].Disposition != reviewpolicy.ArchitectureFollowUp || len(f.created()) != 0 || reviews[0].FilingWarning != "" {
		t.Fatalf("want approval with six verified findings and deferred filing, got %+v", reviews)
	}
	if body := renderReview(reviews[0]); !strings.Contains(body, "Covered by finding 1 at a.go:1 in this review.") {
		t.Errorf("review did not explain the suppressed duplicate:\n%s", body)
	}
	f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
	f.must()
	created := f.created()
	if len(created) != 4 {
		t.Fatalf("filed %d issues, want four after grouping and removing the duplicate: %+v", len(created), created)
	}
	var titles []string
	for _, issue := range created {
		titles = append(titles, issue.Title)
		if issue.Title != reported[0].Title {
			continue
		}
		for _, want := range []string{
			"a.go:1", "a.go:2", "kindling/confirmed.go:7", "Case 1 fails.", "Case 2 fails.", reviewEvidence,
			"Review case 1 works.", "Review case 2 works.",
		} {
			if !strings.Contains(issue.Body, want) {
				t.Errorf("grouped draft is missing %q:\n%s", want, issue.Body)
			}
		}
		if strings.Contains(issue.Body, "unconfirmed.go") || strings.Count(issue.Body, doneWhenHeading) != 1 {
			t.Errorf("grouped draft has the wrong sites or Done-when: %+v", issue)
		}
		assertFiledPriority(t, issue, "p1")
		origin, err := f.s.originOf(issue)
		if err != nil || origin == nil || origin.Key != "review-finding-1" {
			t.Errorf("grouped draft origin = %+v, %v", origin, err)
		}
	}
	slices.Sort(titles)
	if want := []string{reported[0].Title, reported[3].Title, reported[4].Title, reported[5].Title}; !slices.Equal(titles, want) {
		t.Errorf("filed %v, want %v", titles, want)
	}
}

// A duplicate must never drop work when its target lacks a draft.
func TestReviewKeepsDuplicatesWithoutDraftTargets(t *testing.T) {
	raw := reviewResultJSON(outcomeApprove, nitAt("a.go", 1), followUpAt("a.go", 2, leaseDraft()))
	for _, refute := range []bool{false, true} {
		t.Run(fmt.Sprintf("refute=%t", refute), func(t *testing.T) {
			checks := reviewChecks(raw)
			var first any = checks[0]
			if refute {
				first = json.RawMessage(`{"finding":"1","holds":"no","reason":"The suggested name is already used.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}`)
			}
			duplicate := "1"
			checks[1].Duplicate = &duplicate
			result := mustJSON(map[string][]any{"checks": {first, checks[1]}})
			h := &scriptedReviewer{results: []string{raw, result}}
			f, head := reviewFixture(t, h, false, "")
			f.record(doneRow(config.RoleImplementer, withHead(head)))

			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			reviews := f.postedReviews()
			if len(reviews) != 1 || reviews[0].Verdict != outcomeApprove || len(followUpDrafts(reviews[0].Findings)) != 1 {
				t.Fatalf("want an approved review with one draft, got %+v", reviews)
			}
			f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
			f.must()
			if filed := f.created(); len(filed) != 1 || filed[0].Title != leaseDraft().Title {
				t.Fatalf("want the uncovered finding filed, got %+v", filed)
			}
		})
	}
}

// A review must disclose the combined filing limit before merge while keeping
// its approval and all draft work. A limit checked only at filing hides the
// refusal until after merge, and a limit used for the verdict blocks the PR.
func TestReviewWarnsBeforeMergeWhenCombinedDraftsExceedLimit(t *testing.T) {
	raw := reviewResultJSON(outcomeApprove, followUpAt("a.go", 1, tableDraft()))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Limits.FiledDrafts = 2
	started := time.Now()
	kept := duplicateInstance()
	kept.Added = Location{Path: "a.go", Line: 3}
	kept.Decision = decisionIssue
	removed := kept
	removed.Added.Line = 4
	f.record(
		doneRow(config.RoleImplementer, withHead(head), withStarted(started)),
		Attempt{
			Role: config.RoleArchitecture, Outcome: outcomeStructured, Head: head,
			Started: started.Add(time.Second), Instances: []Instance{kept, removed},
			JudgedLines: []string{"line 3", "line that no longer exists"},
		},
	)
	f.postDrafts(started, leaseDraft())

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Verdict != outcomeApprove || len(followUpDrafts(reviews[0].Findings)) != 1 {
		t.Fatalf("want the review approved with its draft intact, got %+v", reviews)
	}
	if notes := f.commentsOn(70, "**Follow-up filing limit.**"); len(notes) != 1 || !strings.Contains(notes[0], "3 drafts; the limit is 2") {
		t.Fatalf("want a pre-merge notice including the surviving architectural draft, got %q", notes)
	}
	if got := f.next(); got.kind != actMerge {
		t.Fatalf("review warning changed merge readiness to %s (%s)", got.kind, got.reason)
	}

	f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
	f.must()
	assertHeld(t, f)
	if len(f.created()) != 0 {
		t.Errorf("want the over-limit batch refused before any draft is filed")
	}
}
