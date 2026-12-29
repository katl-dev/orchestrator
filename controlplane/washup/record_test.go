package washup

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const (
	questionText = "UNTRUSTED_QUESTION"
	contextText  = "UNTRUSTED_CONTEXT"
	batchReason  = "UNTRUSTED_REASON"
	holdText     = "UNTRUSTED_HOLD"
)

// Reject losing resolver spend or attributing it to the enclosing rebase role.
func TestRebaseTurnSpendByRole(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	attempt, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: "7", Runner: "worker", Role: controlplane.RebaseRole, Charged: []int{7},
		Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: "base", Turns: []controlplane.TurnGrant{
			{Role: "resolver", Profile: "test/m/default", Rates: map[string]agent.Price{"m": {Input: 2}}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	leases := controlplane.NewLeases(f.store, controlplane.LeaseConfig{})
	if err := leases.RecordTurnUsage(ctx, "worker", attempt.ID, attempt.Generation, controlplane.TurnUsage{
		Role: "resolver", Final: true, Usage: controlplane.UsageSnapshot{
			Sequence: 1, Usage: map[string]agent.Tokens{"m": {Input: 1_000_000}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	record, err := Build(ctx, f.store, nil, nil, attempt.Granted, attempt.Granted.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	spend := record.sections[3].(*spendSection)
	if spend.byRole["resolver"] != 2 || spend.byRole[controlplane.RebaseRole] != 0 ||
		spend.byItem[7] == nil || spend.byItem[7].dollars != 2 {
		t.Fatalf("washup spend: by role %v, by item %+v", spend.byRole, spend.byItem[7])
	}
}

// Reject treating a Decision lease identity as an issue or counting it twice.
func TestSharedAskCountsAsOneAttempt(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	attempt, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: "ask-batch", Runner: "worker", Role: roles.DecisionRole, Charged: []int{8, 7},
		Profile: "test/m/default", Rates: map[string]agent.Price{"model": {Input: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.finish(attempt, measures.OutcomeDone, 4)
	record, err := Build(ctx, f.store, nil, nil, attempt.Granted, attempt.Granted.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	rows := record.sections[0].(*attemptSection).rows
	if len(rows) != 1 || rows[0].number != 8 || rows[0].id != attempt.ID {
		t.Fatalf("attempt rows = %+v, want one row under the first charged issue", rows)
	}
	spend := record.sections[3].(*spendSection)
	for _, issue := range attempt.Charged {
		if row := spend.byItem[issue]; row == nil || row.dollars != 2 {
			t.Errorf("issue %d spend = %+v, want $2", issue, row)
		}
	}
}

// Reject failing the record on spread work, whose leases name no issue, or
// losing the control issue's charge for a window judgment.
func TestSpreadWindowIsChargedToControlIssue(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	end := strings.Repeat("a", 40)
	read := spreadread.Request{
		Mode: spreadread.Window, End: end, ConfigCommit: end, Settings: spread.Defaults(), Paths: target.SpreadPaths{Code: []string{"**/*.go"}},
	}
	mechanical, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: read.ID(), Runner: "worker", StartHead: end, Inputs: controlplane.LeaseInputs{KindInputs: controlplane.SpreadInputs{Request: read}},
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: controlplane.SpreadWindowItem(end), Runner: "worker", StartHead: end, Role: roles.ArchitectureRole, Charged: []int{17},
		Profile: "test/m/default", Rates: map[string]agent.Price{"model": {Input: 1}},
		Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RoleInputs{Architecture: &roles.ArchitectureContext{
			Window: true, Candidates: []roles.SpreadEvidence{{ID: "key", Measure: roles.SpreadHot}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.finish(attempt, measures.OutcomeDone, 4)
	record, err := Build(ctx, f.store, nil, nil, mechanical.Granted, attempt.Granted.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	rows := record.sections[0].(*attemptSection).rows
	if len(rows) != 1 || rows[0].number != 17 || rows[0].id != attempt.ID {
		t.Fatalf("attempt rows = %+v, want the window judgment under the control issue", rows)
	}
}

// This rejects a record that counts out-of-window activity or bills the whole
// cost of a shared attempt to each charged issue.
func TestWindowMilestonesAndTable(t *testing.T) {
	f := newFixture(t)
	milestones := map[int]github.Milestone{
		4: {Number: 19, Title: "Alpha"},
		2: {Number: 12, Title: "Zebra"},
	}
	type seed struct {
		number        int
		role, profile string
		outcome       measures.Outcome
		dollars       int64
		charged       []int
	}
	seeds := []seed{
		{4, "implementer", "runner/model/medium", measures.OutcomeDone, 4, []int{4, 2}},
		{2, "implementer", "runner/model/high", measures.OutcomeStopped, 1, []int{2}},
		{6, "reviewer", "runner/model/high", measures.OutcomeFailed, 3, []int{6}},
	}
	seedRound := func(cause string) (map[int]string, map[int]string, map[int]string) {
		attempts := make(map[int]string)
		questions := make(map[int]string)
		holds := make(map[int]string)
		for _, s := range seeds {
			attempt := f.grant(s.number, s.role, s.profile, s.charged...)
			f.finish(attempt, s.outcome, s.dollars)
			attempts[s.number] = attempt.ID
			q := question(s.number, cause)
			f.settle(q, decisions.Answered)
			questions[s.number] = decisionID(q)
			h := holdRequest(s.number, cause)
			f.hold(h, 4)
			holds[s.number] = fmt.Sprintf("hold/%d/spend/%s", s.number, cause)
		}
		return attempts, questions, holds
	}
	seedRound("before")
	start := time.Now()
	attemptIDs, decisionIDs, holdIDs := seedRound("inside")
	end := time.Now()
	seedRound("after")

	cap := func(number int) (float64, bool) { return 10, number != 6 }
	record, err := Build(t.Context(), f.store, milestones, cap, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if !record.start.Equal(start) || !record.end.Equal(end) || len(record.sections) != 5 {
		t.Fatalf("record window or sections = %+v", record)
	}
	attempts := record.sections[0].(*attemptSection).rows
	escalations := record.sections[1].(*escalationSection).rows
	answers := record.sections[2].(*decisionSection).rows
	spend := record.sections[3].(*spendSection)
	waits := record.sections[4].(*waitSection).rows
	if len(attempts) != 3 || len(escalations) != 3 || len(answers) != 3 || len(waits) != 6 {
		t.Fatalf("row counts for attempts, escalations, Decisions and waits = %d, %d, %d, %d", len(attempts), len(escalations), len(answers), len(waits))
	}
	checkEvidence := func(e evidence, ids map[int]string) {
		t.Helper()
		if want := ids[e.number]; want == "" || e.id != want || e.milestone != milestones[e.number] {
			t.Errorf("evidence = %+v, want ID %q and milestone %+v", e, want, milestones[e.number])
		}
	}
	for _, a := range attempts {
		checkEvidence(a.evidence, attemptIDs)
		s := seeds[slices.IndexFunc(seeds, func(s seed) bool { return s.number == a.number })]
		if a.role != s.role || a.profile != s.profile || a.outcome != s.outcome || a.need != "prerequisite" || a.verdict != "approve" {
			t.Errorf("attempt details = %+v for seed %+v", a, s)
		}
	}
	for _, e := range escalations {
		checkEvidence(e.evidence, holdIDs)
		first, _ := f.events(e.id)
		if e.category != "spend" || e.pr != e.number+100 || e.wait != end.Sub(first) {
			t.Errorf("open hold = %+v, want spend, PR and wait to end", e)
		}
	}
	for _, a := range answers {
		checkEvidence(a.evidence, decisionIDs)
		if a.kind != "classification" || a.rule != "classify" || a.answer != "continue" || a.answeredBy != "batch" {
			t.Errorf("batch Decision = %+v", a)
		}
	}
	longest := make(map[int]time.Duration)
	for _, w := range waits {
		switch w.state {
		case "decision":
			checkEvidence(w.evidence, decisionIDs)
		case "maintainer":
			checkEvidence(w.evidence, holdIDs)
		default:
			t.Errorf("unexpected wait state %q", w.state)
		}
		longest[w.number] = max(longest[w.number], w.duration)
	}
	if len(spend.byRole) != 2 || spend.byRole["implementer"] != 5 || spend.byRole["reviewer"] != 3 {
		t.Errorf("spend by role = %v", spend.byRole)
	}
	wantSpend := map[int]float64{2: 3, 4: 2, 6: 3}
	wantCharges := map[int][]string{2: {attemptIDs[2], attemptIDs[4]}, 4: {attemptIDs[4]}, 6: {attemptIDs[6]}}
	if len(spend.byItem) != len(wantSpend) {
		t.Errorf("spend items = %v, want three", spend.byItem)
	}
	for n, dollars := range wantSpend {
		got := spend.byItem[n]
		limit, hasCap := cap(n)
		if got == nil || got.dollars != dollars || got.milestone != milestones[n] || got.cap != limit && hasCap ||
			got.hasCap != hasCap || !slices.Equal(slices.Sorted(slices.Values(got.attemptIDs)), slices.Sorted(slices.Values(wantCharges[n]))) {
			t.Errorf("spend for #%d = %+v, want $%.2f with evidence %v and milestone %+v", n, got, dollars, wantCharges[n], milestones[n])
		}
	}

	table := record.Table()
	wantLines := []string{
		fmt.Sprintf("| #6 |  | 0 | 0 | 1 | 1 | continue: 1 | $3.00 / — | %s |  |  |  |  |", longest[6]),
		fmt.Sprintf("| #4 | Alpha | 1 | 0 | 0 | 1 | continue: 1 | $2.00 / $10.00 | %s |  |  |  |  |", longest[4]),
		fmt.Sprintf("| #2 | Zebra | 0 | 1 | 0 | 1 | continue: 1 | $3.00 / $10.00 | %s |  |  |  |  |", longest[2]),
		fmt.Sprintf("| Total |  | 1 | 1 | 1 | 3 | continue: 3 | $8.00 | %s |  |  |  |  |", max(longest[2], longest[4], longest[6])),
	}
	if lines := strings.Split(strings.TrimSuffix(table, "\n"), "\n"); !slices.Equal(lines[2:], wantLines) {
		t.Errorf("table =\n%s\nwant body:\n%s", table, strings.Join(wantLines, "\n"))
	}

	for _, sentinel := range []string{questionText, contextText, batchReason, holdText} {
		for _, observed := range []string{fmt.Sprintf("%+v %+v %+v %+v %+v", attempts, escalations, answers, spend, waits), table} {
			if strings.Contains(observed, sentinel) {
				t.Errorf("record carried free text %q", sentinel)
			}
		}
	}
}

// A terminal default can come from two different causes, and a batch can
// refer a Decision to the maintainer without answering it on their behalf.
func TestDecisionAnswersAndEscalationWait(t *testing.T) {
	f := newFixture(t)
	start := time.Now()
	deadline := question(1, "deadline")
	f.step(deadline)
	f.step(deadline)
	f.now = f.now.Add(2 * time.Hour)
	f.settle(deadline, decisions.Defaulted)
	f.now = f.now.Add(-2 * time.Hour)

	unusable := question(2, "unusable")
	f.asker.answer = ""
	f.settle(unusable, decisions.Defaulted)

	batch := question(3, "batch")
	f.asker.answer = "continue"
	f.settle(batch, decisions.Answered)

	manual := question(4, "manual")
	f.step(manual)
	f.step(manual)
	if _, err := decisions.AnswerDecision(t.Context(), f.store, decisionID(manual), "stop"); err != nil {
		t.Fatal(err)
	}
	f.settle(manual, decisions.Answered)

	escalated := question(5, "escalated")
	escalated.Escalation = decisions.EscalationAccess
	f.asker.answer = "maintainer"
	f.settle(escalated, decisions.Escalated)
	if _, err := decisions.ChooseDecision(t.Context(), f.store, decisionID(escalated), "continue"); err != nil {
		t.Fatal(err)
	}
	if _, err := decisions.ChooseDecision(t.Context(), f.store, decisionID(escalated), "continue"); err != nil {
		t.Fatal(err)
	}

	end := time.Now()
	record, err := Build(t.Context(), f.store, nil, nil, start, end)
	if err != nil {
		t.Fatal(err)
	}
	type facts struct {
		source, answer, choice string
		deadline               bool
	}
	want := map[int]facts{
		1: {"default", "stop", "", true},
		2: {"default", "stop", "", false},
		3: {"batch", "continue", "", false},
		4: {"maintainer", "stop", "", false},
		5: {"maintainer", "maintainer", "continue", false},
	}
	answers := record.sections[2].(*decisionSection).rows
	if len(answers) != len(want) {
		t.Fatalf("Decisions = %+v", answers)
	}
	for _, a := range answers {
		got := facts{a.answeredBy, a.answer, a.choice, a.defaultedAtDeadline}
		if got != want[a.number] {
			t.Errorf("Decision #%d = %+v, want %+v", a.number, got, want[a.number])
		}
	}
	id := decisionID(escalated)
	_, events := f.events(id)
	var raised, chosen, answering time.Time
	var choices int
	for _, event := range events {
		switch event.Cause {
		case "maintainer choice":
			chosen = event.RecordedAt
			choices++
		case "action-needed label set":
			raised = event.RecordedAt
		}
		if event.To == "answering" && event.From != "answering" {
			answering = event.RecordedAt
		}
	}
	escalations := record.sections[1].(*escalationSection).rows
	if len(escalations) != 1 || escalations[0].id != id || escalations[0].category != "access" ||
		choices != 1 || raised.IsZero() || escalations[0].wait != chosen.Sub(raised) {
		t.Errorf("escalation = %+v, want access wait of %s", escalations, chosen.Sub(raised))
	}
	for _, wait := range record.sections[4].(*waitSection).rows {
		if wait.id == id && wait.state == "decision" && (answering.IsZero() || wait.duration != answering.Sub(f.now)) {
			t.Errorf("Decision wait = %s, want %s", wait.duration, answering.Sub(f.now))
		}
	}
	if !strings.Contains(record.Table(), "| Total |  | 0 | 0 | 0 | 1 | continue: 2, stop: 3 |") {
		t.Errorf("table omitted an answer or counted the referral as an answer:\n%s", record.Table())
	}
	choiceWindow, err := Build(t.Context(), f.store, nil, nil, chosen, end)
	if err != nil {
		t.Fatal(err)
	}
	if rows := choiceWindow.sections[2].(*decisionSection).rows; len(rows) != 1 || rows[0].id != id {
		t.Errorf("choice-only window Decisions = %+v, want %q", rows, id)
	}
}

// The first event may predate the window while another event falls inside it.
// For attempts, both sides of the half-open boundary matter independently.
func TestActivityAcrossWindowEdges(t *testing.T) {
	f := newFixture(t)
	ending := f.grant(4, "implementer", "runner/model/medium", 4)
	h := holdRequest(4, "spanning")
	f.hold(h, 4)
	start := time.Now()
	f.finish(ending, measures.OutcomeDone, 1)
	edge := f.grant(2, "implementer", "runner/model/medium", 2)
	delete(f.github.labels, 4)
	delete(f.github.labels, 104)
	f.hold(h, 1)
	end := time.Now()

	for _, tc := range []struct {
		name       string
		start, end time.Time
		attemptIDs []string
		wantHold   bool
	}{
		{"grant at start", edge.Granted, end, []string{edge.ID}, true},
		{"grant at end", start, edge.Granted, []string{ending.ID}, false},
		{"both attempts", start, end, []string{ending.ID, edge.ID}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record, err := Build(t.Context(), f.store, nil, nil, tc.start, tc.end)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, row := range record.sections[0].(*attemptSection).rows {
				ids = append(ids, row.id)
			}
			if !slices.Equal(slices.Sorted(slices.Values(ids)), slices.Sorted(slices.Values(tc.attemptIDs))) {
				t.Errorf("attempt IDs = %v, want %v", ids, tc.attemptIDs)
			}
			holds := record.sections[1].(*escalationSection).rows
			if tc.wantHold {
				if len(holds) != 1 {
					t.Fatalf("holds = %+v, want one", holds)
				}
				first, events := f.events(holds[0].id)
				last := events[len(events)-1]
				if last.To != "released" || holds[0].wait != last.RecordedAt.Sub(first) {
					t.Errorf("released hold wait = %s, want %s", holds[0].wait, last.RecordedAt.Sub(first))
				}
			} else if len(holds) != 0 {
				t.Errorf("holds = %+v, want none", holds)
			}
		})
	}
}

type fixture struct {
	t       *testing.T
	now     time.Time
	store   *controlplane.Store
	github  *fakeGitHub
	asker   *fakeAsker
	service *decisions.Decisions
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &fixture{
		t: t, store: store, now: time.Now().Add(-time.Minute),
		github: &fakeGitHub{comments: make(map[int][]decisions.Comment), labels: make(map[int][]string)},
		asker:  &fakeAsker{answer: "continue"},
	}
	f.service, err = decisions.New(store, f.github, f.asker, decisions.Config{
		Prefix: "seter", Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) grant(number int, role, profile string, charged ...int) controlplane.AttemptRecord {
	f.t.Helper()
	record, err := f.store.GrantAttempt(f.t.Context(), controlplane.Grant{
		WorkItem: controlplane.IssueKey(number).ID, Role: role, Profile: profile, Charged: charged,
		Rates: map[string]agent.Price{"model": {Input: 1}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return record
}

func (f *fixture) finish(record controlplane.AttemptRecord, outcome measures.Outcome, dollars int64) {
	f.t.Helper()
	_, _, err := f.store.EndAttempt(f.t.Context(), record.ID, controlplane.AttemptResult{
		Outcome: outcome, Need: "prerequisite", Verdict: "approve", UsageSequence: 1, UsageFinal: true,
		Usage: map[string]agent.Tokens{"model": {Input: dollars * 1_000_000}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func question(number int, cause string) decisions.Question {
	return decisions.Question{
		Target: number, Rule: "classify", Cause: cause, Kind: "classification", Urgent: true,
		Text: questionText, Context: contextText, Options: []string{"continue", "stop"},
		Default: "stop", Deadline: time.Hour,
	}
}

func decisionID(q decisions.Question) string {
	return fmt.Sprintf("%d/%s/%s", q.Target, q.Rule, q.Cause)
}

func (f *fixture) step(q decisions.Question) decisions.Outcome {
	f.t.Helper()
	outcome, _, err := f.service.Settle(f.t.Context(), q)
	if err != nil {
		f.t.Fatal(err)
	}
	return outcome
}

func (f *fixture) settle(q decisions.Question, state decisions.State) {
	f.t.Helper()
	var outcome decisions.Outcome
	for range 12 {
		outcome = f.step(q)
		if outcome.State == state {
			return
		}
	}
	f.t.Fatalf("Decision %q = %s, want %s", decisionID(q), outcome.State, state)
}

func holdRequest(number int, cause string) decisions.HoldRequest {
	return decisions.HoldRequest{Number: number, Category: decisions.HoldSpend, Cause: cause, What: holdText}
}

func (f *fixture) hold(request decisions.HoldRequest, steps int) {
	f.t.Helper()
	for range steps {
		if _, _, err := f.service.Hold(f.t.Context(), request); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) events(id string) (time.Time, []controlplane.Event) {
	f.t.Helper()
	events, err := f.store.Events(f.t.Context(), controlplane.Key{Kind: controlplane.Decision, ID: id})
	if err != nil || len(events) == 0 {
		f.t.Fatalf("events for %q = %v, %v", id, events, err)
	}
	return events[0].RecordedAt, events
}

type fakeAsker struct {
	answer string
}

func (*fakeAsker) Send(context.Context, decisions.Batch) error { return nil }

func (a *fakeAsker) Result(context.Context, decisions.Batch) (json.RawMessage, bool, error) {
	return fmt.Appendf(nil, `{"answers":[{"item":"1","answer":%q,"reason":%q}]}`, a.answer, batchReason), true, nil
}

type fakeGitHub struct {
	comments map[int][]decisions.Comment
	labels   map[int][]string
	lastID   int64
}

func (g *fakeGitHub) Comments(_ context.Context, number int) ([]decisions.Comment, error) {
	return g.comments[number], nil
}

func (g *fakeGitHub) CreateComment(_ context.Context, number int, body string) (int64, error) {
	g.lastID++
	g.comments[number] = append(g.comments[number], decisions.Comment{
		ID: g.lastID, Body: body, URL: fmt.Sprintf("https://example.test/comments/%d", g.lastID),
	})
	return g.lastID, nil
}

func (g *fakeGitHub) DeleteComment(_ context.Context, number int, id int64) error {
	g.comments[number] = slices.DeleteFunc(g.comments[number], func(comment decisions.Comment) bool { return comment.ID == id })
	return nil
}

func (g *fakeGitHub) Labels(_ context.Context, number int) ([]string, error) {
	return g.labels[number], nil
}

func (*fakeGitHub) IssueTimeline(context.Context, int) ([]github.IssueEvent, error) {
	return nil, nil
}

func (g *fakeGitHub) EnsureLabel(_ context.Context, number int, label string) error {
	if slices.ContainsFunc(g.labels[number], func(current string) bool { return issues.SameLabel(current, label) }) {
		return nil
	}
	g.labels[number] = append(g.labels[number], label)
	return nil
}

func (*fakeGitHub) OpenPullRequest(_ context.Context, number int) (int, error) {
	return number + 100, nil
}
