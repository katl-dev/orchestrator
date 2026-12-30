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

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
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
func reviewResultJSON(verdict string, findings ...issue.Finding) string {
	entries := make([]templateFinding, 0, len(findings))
	for _, f := range findings {
		entry := templateFinding{
			At: f.Location, Question: reviewpolicy.Defect, Origin: reviewpolicy.Change, Trigger: reviewpolicy.Ordinary,
			Consequence: reviewpolicy.WrongResult, Effect: f.Body, OnMain: "The prior behaviour holds.",
			Elsewhere: []ledger.Location{}, Evidence: reviewEvidence, Title: "Address the finding",
			DoneWhen: "The cited case works.",
		}
		switch {
		case f.Severity == issue.SeverityFollowUp:
			entry.Trigger = reviewpolicy.Coinciding
			entry.Title = f.Draft.Title
		case f.Severity == issue.SeverityNit:
			entry.Consequence = reviewpolicy.Cosmetic
			line := fmt.Sprintf("line %d", f.Line)
			entry.Edit = []issue.TemplateLineEdit{{At: f.Location, Text: &line, Replace: []string{fmt.Sprintf("Line %d", f.Line)}}}
		case f.Ground == issue.GroundDoneWhen:
			entry.Question = reviewpolicy.DoneWhen
		case f.Ground == issue.GroundRule:
			entry.Question = reviewpolicy.Rule
		}
		if f.Carries != 0 {
			carries := strconv.Itoa(f.Carries)
			entry.Carries = &carries
		}
		entries = append(entries, entry)
	}
	var openDecision *string
	if verdict == ledger.OutcomeDesign {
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

func blockingAt(path string, line int, ground string, carries int) issue.Finding {
	return issue.Finding{Location: ledger.Location{Path: path, Line: line}, Severity: issue.SeverityBlocking, Ground: ground, Carries: carries, Body: fmt.Sprintf("defect at %s:%d", path, line)}
}

// reviewFixture prepares a pull request on branch kindling/issue-7 whose head
// is returned, with the scripted reviewer configured. With earlier set, the head
// changes only line 5 of a.go. The pull request holds a review of the previous
// commit with the supplied findings, defaulting to a nit and a blocker at a.go:2.
func reviewFixture(t *testing.T, h *scriptedReviewer, earlier bool, earlierProfile string, findings ...issue.Finding) (*fixture, string) {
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
			findings = []issue.Finding{nitAt("a.go", 1), blockingAt("a.go", 2, issue.GroundRule, 0)}
		}
		f.seedReview(issue.Review{
			Head: reviewed, Verdict: ledger.OutcomeChanges, Profile: earlierProfile,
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
func (f *fixture) postedReviews() []issue.Review {
	f.t.Helper()
	var reviews []issue.Review
	for _, r := range f.document().PullRequests[70].Reviews {
		reviews = append(reviews, r.Value)
	}
	return reviews
}

func (f *fixture) reviewerAttempts() []ledger.Attempt {
	var found []ledger.Attempt
	for _, a := range f.ledger() {
		if a.Role == config.RoleReviewer {
			found = append(found, a)
		}
	}
	return found
}

// A repair turn resumes the reviewer's session and is priced as one. Rejects
// starting a fresh session, or charging the repair as a full run.
func TestInvalidFindingGetsTheRepairTurn(t *testing.T) {
	repaired := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 3, issue.GroundRegression, 0))
	invalid := strings.Replace(repaired, `"trigger":"ordinary"`, `"trigger":null`, 1)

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
	if len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0].Ground != issue.GroundRegression {
		t.Fatalf("posted reviews %+v, want one with the repaired finding", reviews)
	}
	attempts := f.reviewerAttempts()
	if len(attempts) != 1 || attempts[0].Outcome != ledger.OutcomeChanges || attempts[0].Session != "s1" || attempts[0].CostIncomplete {
		t.Fatalf("reviewer ledger entries %+v, want one changes in s1 with complete cost", attempts)
	}
	// 3 tokens for the first run and 2 more for the resumed one, at $1 a token.
	if math.Abs(attempts[0].Cost-5) > 1e-9 {
		t.Errorf("cost = %v, want 5", attempts[0].Cost)
	}
	wantUsage := []ledger.ModelUsage{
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
}

// Reject treating a second refused result like any other failed review.
func TestTwoRefusedReviewsHold(t *testing.T) {
	refused := ledger.Attempt{Role: config.RoleReviewer, Outcome: ledger.OutcomeFailed, Refused: true, Head: "head"}
	o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{refused, refused}}}}

	if act := derive(o, testLimits); act.kind != actEscalate || act.statement.Cause != ledger.CauseRefused {
		t.Errorf("a second refusal gave %+v, want a hold for the refused result", act)
	}
}

// Replacing an interrupted repair session must supply the original review
// brief and refused findings as well as the instructions for repairing them.
func TestInterruptedReviewRepairRestartsWithItsFindings(t *testing.T) {
	repaired := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 3, issue.GroundRegression, 0))
	invalid := strings.Replace(repaired, `"trigger":"ordinary"`, `"trigger":null`, 1)
	repairStarted := filepath.Join(t.TempDir(), "repair-started")
	h := &scriptedReviewer{
		results: []string{invalid, repaired, repaired, confirmReview(repaired)},
		scripts: []string{"", fmt.Sprintf(`touch %q
while :; do sleep 0.05; done`, repairStarted)},
	}
	f, _ := reviewFixture(t, h, false, "")
	s := f.s
	s.setSlots(1)
	s.rankBy(map[int]rankKey{8: {number: 8, priority: p0}})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(func() { cancel(); s.jobs.Wait() })
	o, err := s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.start(ctx, o, action{kind: actReview}, "review", func(ctx context.Context, j *attempt.Job) error {
		return runReviewJob(s, ctx, j, o, "two/c/low", "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "resumed repair child", func() bool {
		_, err := os.Stat(repairStarted)
		return err == nil
	})
	urgent := observed{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 8}}}
	releaseP0 := make(chan struct{})
	runP0 := func(ctx context.Context, _ *attempt.Job) error {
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
	s.sched.Done(8)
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
	if len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0].Ground != issue.GroundRegression {
		t.Errorf("posted reviews %+v, want one with the repaired finding", reviews)
	}
}

// Rewriting the issue's ledger after a rate change must keep the old row's
// rate and charge and apply the new rate to the new row.
func TestReviewLedgerKeepsHistoricalRatesAndSpend(t *testing.T) {
	approved := reviewResultJSON(ledger.OutcomeApprove)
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
		attempts[0].Outcome != ledger.OutcomeApprove || attempts[1].Outcome != ledger.OutcomeApprove || len(f.postedReviews()) != 2 {
		t.Fatalf("want two approvals and no checker attempts, got %+v", attempts)
	}
	first := ledger.ModelUsage{Tokens: agent.Usage{Model: "m", Input: 3}, Price: agent.Price{Input: 1e6}}
	second := ledger.ModelUsage{Tokens: agent.Usage{Model: "m", Input: 3}, Price: agent.Price{Input: 2e6}}
	if attempts[0].Cost != 3 || !slices.Equal(attempts[0].Usage, []ledger.ModelUsage{first}) ||
		attempts[1].Cost != 6 || !slices.Equal(attempts[1].Usage, []ledger.ModelUsage{second}) {
		t.Errorf("reviewer ledger entries = %+v, want charges of $3 and $6 with their applied rates", attempts)
	}
	var ledgers []string
	for _, comment := range f.state().Comments[7] {
		if comment.User.Login == "me" && strings.Contains(comment.Body, issue.MarkerPrefix(issue.KindLedger)) {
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

// Reject promoting a capped follow-up when it is reported again after its
// approval has been carried over a rebase.
func TestLaterRoundCarriesCappedFollowUpAfterRebase(t *testing.T) {
	first := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 9, issue.GroundRule, 0))
	repeated := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 9, issue.GroundRule, 1))
	h := &scriptedReviewer{results: []string{first, confirmReview(first), repeated, confirmReview(repeated)}}
	f, head := reviewFixture(t, h, true, "two/c/low")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	approval := reviews[len(reviews)-1]
	if approval.Head != head || approval.Verdict != ledger.OutcomeApprove || len(approval.Findings) != 1 ||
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
	branch := issue.BranchName(7)
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+branch)
	reviews = f.postedReviews()
	carried := reviews[len(reviews)-1]
	if rebased == head || carried.Head != rebased || carried.Carried == nil ||
		carried.Verdict != ledger.OutcomeApprove || !carried.Findings[0].Capped {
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
	if got.Head != head || got.Verdict != ledger.OutcomeApprove || len(got.Findings) != 1 {
		t.Fatalf("last review = %+v, want approval with the carried finding", got)
	}
	finding := got.Findings[0]
	if finding.Carries != 1 || finding.Disposition != reviewpolicy.FollowUp || !finding.Capped || finding.Draft == nil ||
		finding.Draft.Key != approval.Findings[0].Draft.Key {
		t.Errorf("last finding = %+v, want the capped follow-up and its draft", finding)
	}
}

// After a rebase the reviewer sees the zero-context diff that sets which
// lines can support new blocking findings. An ancestry check would hide it,
// and a context diff would report more of a.go as added than the cap uses.
func TestLaterRoundAfterRebaseSeesTheDiffThatCaps(t *testing.T) {
	raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 5, issue.GroundRule, 0), blockingAt("a.go", 9, issue.GroundRule, 0))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, reviewed := reviewFixture(t, h, false, "")
	r := f.repo
	// The earlier head must already be in the mirror when the branch moves.
	r.Fetch()
	r.Commit("main", map[string]string{"b.go": "package example\n"}, "main moves")
	branch := issue.BranchName(7)
	r.Run(r.Origin, "checkout", "-q", branch)
	r.Run(r.Origin, "rebase", "-q", "main")
	r.Run(r.Origin, "checkout", "-q", "main")

	lines := r.Run(r.Origin, "show", reviewed+":a.go") + "\n"
	fixed := strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)
	head := r.Commit(branch, map[string]string{"a.go": fixed}, "fix")
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })
	f.seedReview(issue.Review{
		Head: reviewed, Verdict: ledger.OutcomeChanges, Profile: "one/a/high",
		Findings: []issue.Finding{blockingAt("a.go", 2, issue.GroundRule, 0)},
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
	if got := findings[0]; got.Path != "a.go" || got.Line != 5 || got.Severity != issue.SeverityBlocking || got.Capped {
		t.Errorf("first finding = %+v, want a blocking finding at a.go:5", got)
	}
	if got := findings[1]; got.Path != "a.go" || got.Line != 9 || got.Severity != issue.SeverityFollowUp || !got.Capped {
		t.Errorf("second finding = %+v, want a finding capped to a follow-up at a.go:9", got)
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
func followUpAt(path string, line int, d issue.Draft) issue.Finding {
	return issue.Finding{Location: ledger.Location{Path: path, Line: line}, Severity: issue.SeverityFollowUp, Ground: "none", Body: "worth doing: " + d.Title, Draft: &d}
}

func nitAt(path string, line int) issue.Finding {
	return issue.Finding{Location: ledger.Location{Path: path, Line: line}, Severity: issue.SeverityNit, Body: "nit"}
}

// The job's refusal is the loop's to store: the checker starts its own session
// under its role's schema without web tools, repairs in that session, and one
// refused check leads to another review.
func TestRefusedCheckerLeadsToAnotherReview(t *testing.T) {
	raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 1, issue.GroundRule, 0))
	refused := checkResultJSON()
	h := &scriptedReviewer{results: []string{raw, refused, refused}}
	f, _ := reviewFixture(t, h, false, "")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	if len(h.specs) != 3 || h.specs[1].Resume != "" || h.specs[2].Resume != "s1" ||
		h.specs[1].Web || string(h.specs[1].ResultSchema) != string(checkerTemplate.Schema()) {
		t.Fatalf("launches = %+v, want a fresh checker without web tools and one repair in its session", h.specs)
	}
	attempts := f.ledger()
	if len(attempts) != 2 || attempts[0].Outcome != ledger.OutcomeFailed || !attempts[1].Refused || len(f.postedReviews()) != 0 {
		t.Fatalf("attempts = %+v, want both failed and no review", attempts)
	}
	requireNext(t, f, actReview)
}

// Startup settles both checkpoints from an interrupted review. Counting them
// separately would exhaust the allowance after one crash.
func TestInterruptedCheckerLeavesOneReviewFailure(t *testing.T) {
	f, head := reviewFixture(t, &scriptedReviewer{}, false, "")
	for crash := range 2 {
		started := time.Now()
		for i, role := range []string{config.RoleReviewer, config.RoleChecker} {
			if err := (issueLaunches{store: f.s.store, n: 7}).Save(attemptRow(role, withHead(head), withStarted(started.Add(time.Duration(i)*time.Second))), nil); err != nil {
				t.Fatal(err)
			}
		}
		f.reopenStore()
		if n, _ := f.document().Ledger.TrailingHarnessFailures(); n != crash+1 {
			t.Fatalf("after %d crashes, counted %d failed reviews", crash+1, n)
		}
		if crash == 0 {
			requireNext(t, f, actReview)
		}
	}
	requireNext(t, f, actEscalate)
}

// An unchanged plan's draft cannot suppress a finding, and a collision with
// the writer's key is resolved by Kindling without a finder repair.
func TestReviewDuplicateAndGeneratedKeyUseTheMergedWritersDrafts(t *testing.T) {
	raw := reviewResultJSON(ledger.OutcomeApprove, followUpAt("a.go", 1, tableDraft()))
	checks := reviewChecks(raw)
	planOnly := "plan-only"
	checks[0].Duplicate = &planOnly
	h := &scriptedReviewer{results: []string{raw, checkResultJSON(checks...), confirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	started := time.Now()
	unchanged := started.Add(time.Second)
	f.record(
		doneRow(config.RoleImplementer, withHead(head), withStarted(started)),
		doneRow(config.RoleImplementer, withHead(head), withStarted(unchanged), func(a *ledger.Attempt) { a.Unchanged = true }),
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
	origin, err := issue.OriginOf(filed[1], f.s.trusts)
	if err != nil || origin == nil || origin.Key != "review-finding-1-2" {
		t.Errorf("want a distinct generated origin key, got %+v, %v", origin, err)
	}
	author, err := f.s.store.Load(filed[0].Number)
	if err != nil || len(author.FiledReviewFollowUps) != 0 {
		t.Fatalf("the author's review-like key got review provenance: %+v, %v", author.FiledReviewFollowUps, err)
	}
	record := f.filedReviewFollowUp(filed[1].Number)
	if record.Key != "review-finding-1-2" || record.Origin.Finding != 1 || record.Exclusion != "" {
		t.Fatalf("the renamed key lost its review finding: %+v", record)
	}
}

// Deliberate duplication: trialFinding in jobs/review builds the same finding.
// Join them if the job's result types are shared.
func trialReviewFinding() (templateFinding, templateCheck) {
	f := templateFinding{
		At: ledger.Location{Path: "lease.go", Line: 7}, Title: "Refresh the expired runner lease",
		Effect: "The runner stops polling after expiry.", Evidence: "The expired branch exits the poll loop.",
		DoneWhen: "The runner polls again after an expired lease.", OnMain: "The prior behaviour holds.",
		Question: reviewpolicy.Defect, Origin: reviewpolicy.Change, Trigger: reviewpolicy.Coinciding,
		Consequence: reviewpolicy.WrongResult, Elsewhere: []ledger.Location{},
	}
	c := templateCheck{
		Finding: "1", Holds: "yes", Reason: "The code shows the behaviour.",
		Origin: reviewpolicy.Change, Trigger: reviewpolicy.Coinciding, Consequence: reviewpolicy.WrongResult,
		Confirmed: []ledger.Location{},
	}
	return f, c
}

// Drafting every verified finding as a task is insufficient evidence that it
// was an ordinary, single-site follow-up with all the finding text intact.
func TestStoredReviewFollowUpProvenance(t *testing.T) {
	site := ledger.Location{Path: "lease_test.go", Line: 3}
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
			var earlier *issue.Review
			switch tc.name {
			case "architectural with an additional site":
				finding.Elsewhere, check.Confirmed = []ledger.Location{site}, []ledger.Location{site}
			case "capped blocker":
				check.Trigger = reviewpolicy.Ordinary
				earlier = &issue.Review{}
			}
			findings, checks := []templateFinding{finding}, []templateCheck{check}
			if tc.name == "grouped" {
				finding.At.Line++
				group := "lease expiry"
				checks[0].Group, check.Group, check.Finding = &group, &group, "2"
				findings, checks = append(findings, finding), append(checks, check)
			}
			r := storedReview(t, findings, checks, earlier)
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
			// jobs/review marks these as it judges. What filing does with
			// the mark is what is tested here.
			case "truncated evidence", "missing effect", "missing evidence", "missing criteria":
				r.Findings[0].DraftEvidence.Exclusion = tc.exclusion
			}

			f := newMergedReviewFiling(t, r)
			f.reopenStore()
			f.must()
			filed := f.created()
			if len(filed) != 1 || f.state().Issue.State != "closed" || filed[0].HasLabel(issue.LabelNoPlan) {
				t.Fatalf("expected normal filing and closure, got %+v", filed)
			}
			got := f.filedReviewFollowUp(filed[0].Number)
			if got.SourcePR != 70 || got.Origin.Head != r.Head || got.Origin.Round != 1 || got.Origin.Finding != 1 ||
				got.Origin.At != findings[0].At || got.Origin.AdditionalSites != tc.additionalSites || got.Exclusion != tc.exclusion ||
				got.Revision != filing.Revision(filed[0].Title, filed[0].Body) {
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
	confirmed := ledger.Location{Path: "lease_test.go", Line: 3}
	for _, mode := range []string{"architectural", "same site"} {
		t.Run(mode, func(t *testing.T) {
			finding, check := trialReviewFinding()
			duplicate, duplicateCheck := finding, check
			if mode != "same site" {
				duplicate.At.Line++
			}
			first := "1"
			duplicateCheck.Finding, duplicateCheck.Duplicate = "2", &first
			wantSites := []ledger.Location{duplicate.At}
			if mode == "architectural" {
				duplicate.Elsewhere, duplicateCheck.Confirmed = []ledger.Location{confirmed}, []ledger.Location{confirmed}
				wantSites = append(wantSites, confirmed)
			}
			findings, checks := []templateFinding{finding, duplicate}, []templateCheck{check, duplicateCheck}
			r := storedReview(t, findings, checks, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			f.reopenStore()
			f.must()
			filed := f.created()
			if len(filed) != 1 || r.Verdict != ledger.OutcomeApprove {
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
	findings, checks := []templateFinding{}, []templateCheck{}
	group := "lease failure"
	for i := 1; i <= 9; i++ {
		finding, check := trialReviewFinding()
		finding.At = ledger.Location{Path: "primary.go", Line: i}
		finding.Title = "Repair lease failure"
		finding.DoneWhen = fmt.Sprintf("Lease case %d succeeds.", i)
		finding.Effect, finding.Evidence = strings.Repeat("e", 4000), strings.Repeat("v", 4000)
		finding.Elsewhere = []ledger.Location{{Path: "confirmed.go", Line: i}}
		check.Finding, check.Group, check.Confirmed = strconv.Itoa(i), &group, finding.Elsewhere
		findings, checks = append(findings, finding), append(checks, check)
	}
	d := *storedReview(t, findings, checks, nil).Findings[0].Draft
	for _, match := range []bool{false, true} {
		t.Run(fmt.Sprintf("match=%t", match), func(t *testing.T) {
			f := newFiling(t)
			if match {
				f.add(github.Issue{Number: 50, Title: d.Title, Body: strings.ReplaceAll(d.Body, ", confirmed.go:", ", existing.go:")})
			}
			stood := f.mustFile(d)[0]
			body := stood.Issue.Body
			if match {
				comments := f.commentsOn(50, issue.MarkerPrefix(issue.KindDraft))
				if len(comments) != 1 {
					t.Fatalf("want one match comment, got %d", len(comments))
				}
				body = comments[0]
			}
			if stood.Matched != match || len(body) > issue.MaxCommentBody || strings.Count(body, issue.DoneWhenHeading) != 1 {
				t.Fatalf("match=%t, body size=%d, Done-when headings=%d", stood.Matched, len(body), strings.Count(body, issue.DoneWhenHeading))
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

// These checks reject a batch cap, filing each finding separately, filing a
// duplicate, omitting a confirmed site or copying an unconfirmed site.
func TestReviewFilesGroupedFollowUpsWithoutACap(t *testing.T) {
	var reported []templateFinding
	var checks []templateCheck
	group, duplicate := "wider failure", "1"
	for i := 1; i <= 6; i++ {
		f := templateFinding{
			At: ledger.Location{Path: "a.go", Line: i}, Question: reviewpolicy.Defect, Origin: reviewpolicy.Change,
			Trigger: reviewpolicy.Ordinary, Consequence: reviewpolicy.WrongResult, Elsewhere: []ledger.Location{},
			Title: fmt.Sprintf("Correct review case %d", i), DoneWhen: fmt.Sprintf("Review case %d works.", i),
			Effect: fmt.Sprintf("Case %d fails.", i), Evidence: reviewEvidence, OnMain: "The prior behaviour holds.",
		}
		check := templateCheck{
			Finding: strconv.Itoa(i), Holds: "yes", Reason: "The code shows the behaviour.",
			Origin: reviewpolicy.Change, Trigger: reviewpolicy.Coinciding, Consequence: reviewpolicy.WrongResult,
			Confirmed: []ledger.Location{},
		}
		switch i {
		case 1:
			site := ledger.Location{Path: "kindling/confirmed.go", Line: 7}
			f.Elsewhere = []ledger.Location{site, {Path: "unconfirmed.go", Line: 8}}
			check.Confirmed, check.Group = []ledger.Location{site}, &group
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
	if len(reviews) != 1 || reviews[0].Verdict != ledger.OutcomeApprove || len(reviews[0].Findings) != 6 ||
		reviews[0].Findings[0].Disposition != reviewpolicy.ArchitectureFollowUp || len(f.created()) != 0 || reviews[0].FilingWarning != "" {
		t.Fatalf("want approval with six verified findings and deferred filing, got %+v", reviews)
	}
	f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
	f.must()
	created := f.created()
	if len(created) != 4 {
		t.Fatalf("filed %d issues, want four after grouping and removing the duplicate: %+v", len(created), created)
	}
	var titles []string
	for _, ghIssue := range created {
		titles = append(titles, ghIssue.Title)
		if ghIssue.Title != reported[0].Title {
			continue
		}
		assertFiledPriority(t, ghIssue, "p1")
		origin, err := issue.OriginOf(ghIssue, f.s.trusts)
		if err != nil || origin == nil || origin.Key != "review-finding-1" {
			t.Errorf("grouped draft origin = %+v, %v", origin, err)
		}
	}
	slices.Sort(titles)
	if want := []string{reported[0].Title, reported[3].Title, reported[4].Title, reported[5].Title}; !slices.Equal(titles, want) {
		t.Errorf("filed %v, want %v", titles, want)
	}
}

// A review must disclose the combined filing limit before merge while keeping
// its approval and all draft work. A limit checked only at filing hides the
// refusal until after merge, and a limit used for the verdict blocks the PR.
func TestReviewWarnsBeforeMergeWhenCombinedDraftsExceedLimit(t *testing.T) {
	raw := reviewResultJSON(ledger.OutcomeApprove, followUpAt("a.go", 1, tableDraft()))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Limits.FiledDrafts = 2
	started := time.Now()
	kept := duplicateInstance()
	kept.Added = ledger.Location{Path: "a.go", Line: 3}
	kept.Decision = ledger.DecisionIssue
	removed := kept
	removed.Added.Line = 4
	f.record(
		doneRow(config.RoleImplementer, withHead(head), withStarted(started)),
		ledger.Attempt{
			Role: config.RoleArchitecture, Outcome: ledger.OutcomeStructured, Head: head,
			Started: started.Add(time.Second), Instances: []ledger.Instance{kept, removed},
			JudgedLines: []string{"line 3", "line that no longer exists"},
		},
	)
	f.postDrafts(started, leaseDraft())

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Verdict != ledger.OutcomeApprove || len(followUpDrafts(reviews[0].Findings)) != 1 {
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
