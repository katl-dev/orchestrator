package decisions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	ghapi "github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

const actionLabel = "seter/action-needed"

var errWrite = errors.New("simulated GitHub write failure")

type github struct {
	comments map[int][]decisions.Comment
	labels   map[int][]string
	writes   []string
	// targets records each write with the issue or pull request it went to.
	targets     []string
	openPR      map[int]int
	loseCreate  bool
	failLabel   bool
	failLabelOn int
	afterLabel  func(int)
	labelErrors map[int]error
	lastID      int64
	hiddenID    int64
	hideFor     int
	now         time.Time
	timeline    map[int][]ghapi.IssueEvent
}

func (g *github) Comments(_ context.Context, number int) ([]decisions.Comment, error) {
	if g.hideFor > 0 {
		g.hideFor--
		return slices.DeleteFunc(slices.Clone(g.comments[number]), func(c decisions.Comment) bool { return c.ID == g.hiddenID }), nil
	}
	return g.comments[number], nil
}

func (g *github) CreateComment(_ context.Context, number int, body string) (int64, error) {
	g.lastID++
	id := g.lastID
	g.comments[number] = append(g.comments[number], decisions.Comment{
		ID: id, Body: body, URL: fmt.Sprintf("https://github.test/%d#comment-%d", number, id), CreatedAt: g.now,
	})
	g.timeline[number] = append(g.timeline[number], ghapi.IssueEvent{ID: id, Event: "commented", CreatedAt: g.now})
	g.writes = append(g.writes, "comment")
	g.targets = append(g.targets, fmt.Sprintf("comment:%d", number))
	if g.loseCreate {
		g.loseCreate = false
		return 0, errWrite
	}
	return id, nil
}

func (g *github) DeleteComment(_ context.Context, number int, id int64) error {
	before := len(g.comments[number])
	g.comments[number] = slices.DeleteFunc(g.comments[number], func(c decisions.Comment) bool { return c.ID == id })
	if len(g.comments[number]) == before {
		return &ghapi.StatusError{Status: 404}
	}
	return nil
}

func (g *github) Labels(_ context.Context, number int) ([]string, error) {
	return g.labels[number], g.labelErrors[number]
}

func (g *github) IssueTimeline(_ context.Context, number int) ([]ghapi.IssueEvent, error) {
	return g.timeline[number], nil
}

func (g *github) EnsureLabel(_ context.Context, number int, label string) error {
	if slices.ContainsFunc(g.labels[number], func(current string) bool { return issues.SameLabel(current, label) }) {
		return nil
	}
	if g.failLabel {
		g.failLabel = false
		return errWrite
	}
	if g.failLabelOn == number {
		return errWrite
	}
	g.addLabel(number, label)
	g.writes = append(g.writes, "label")
	g.targets = append(g.targets, fmt.Sprintf("label:%d", number))
	if g.afterLabel != nil {
		g.afterLabel(number)
	}
	return nil
}

func (g *github) addLabel(number int, label string) {
	g.labels[number] = append(g.labels[number], label)
	g.labelEvent(number, "labeled", label)
}

func (g *github) removeLabel(number int) {
	g.labels[number] = slices.DeleteFunc(g.labels[number], func(label string) bool {
		if !issues.SameLabel(label, actionLabel) {
			return false
		}
		g.labelEvent(number, "unlabeled", label)
		return true
	})
}

func (g *github) labelEvent(number int, action, label string) {
	// Comment and event IDs need not order the entries within the second.
	event := ghapi.IssueEvent{ID: int64(1000 - len(g.timeline[number])), Event: action, CreatedAt: g.now}
	event.Label.Name = label
	g.timeline[number] = append(g.timeline[number], event)
}

func (g *github) OpenPullRequest(_ context.Context, issue int) (int, error) {
	return g.openPR[issue], nil
}

type asker struct {
	sends   []decisions.Batch
	batches map[string]decisions.Batch
	script  func(decisions.Batch) []byte
}

func (a *asker) Send(_ context.Context, batch decisions.Batch) error {
	a.sends = append(a.sends, batch)
	a.batches[batch.ID] = batch
	return nil
}

func (a *asker) Result(_ context.Context, batch decisions.Batch) (json.RawMessage, bool, error) {
	if _, ok := a.batches[batch.ID]; !ok {
		return nil, false, fmt.Errorf("asked for result of unsent batch %s", batch.ID)
	}
	script := a.script(batch)
	var result json.RawMessage
	var ended bool
	err := fake.New("", script).Decode(nil, bytes.NewReader(script), func(event agent.Event) error {
		switch event.Kind {
		case agent.EventResult:
			result = event.Result
		case agent.EventEnd:
			ended = true
		}
		return nil
	})
	return result, ended, err
}

const usable = `{"Kind":"result","Result":{"answers":[{"item":"1","answer":"continue","reason":"The checks support it."}]}}
{"Kind":"end","End":"done"}`

type fixture struct {
	t         *testing.T
	path      string
	now       time.Time
	store     *controlplane.Store
	decisions *decisions.Decisions
	gh        *github
	asker     *asker
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		t:    t,
		path: filepath.Join(t.TempDir(), "seter.db"),
		now:  time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC),
		gh: &github{
			comments: make(map[int][]decisions.Comment), labels: make(map[int][]string),
			now: time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC), timeline: make(map[int][]ghapi.IssueEvent),
		},
		asker: &asker{
			batches: make(map[string]decisions.Batch),
			script:  func(decisions.Batch) []byte { return []byte(usable) },
		},
	}
	if _, err := controlplane.Init(t.Context(), f.path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	f.open()
	return f
}

func (f *fixture) open() {
	f.t.Helper()
	store, err := controlplane.Open(f.t.Context(), f.path, "o/r")
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = store.Close() })
	f.store = store
	f.decisions, err = decisions.New(store, f.gh, f.asker, decisions.Config{
		Prefix: "seter", Now: func() time.Time { return f.now },
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func question(number int) decisions.Question {
	return decisions.Question{
		Target: number, Rule: "classify", Cause: "head", Kind: "classification", Context: "cut",
		Text: "What should happen next?", Options: []string{"stop", "continue"}, Default: "stop",
		Deadline: time.Hour, Links: []int{71},
	}
}

func (f *fixture) step(q decisions.Question) decisions.Outcome {
	f.t.Helper()
	outcome, _, err := f.decisions.Settle(f.t.Context(), q)
	if err != nil {
		f.t.Fatal(err)
	}
	return outcome
}

func (f *fixture) arrive(questions ...decisions.Question) {
	f.t.Helper()
	for _, q := range questions {
		f.step(q)
		f.step(q)
	}
}

func (f *fixture) drive(questions ...decisions.Question) {
	f.t.Helper()
	for range 12 {
		for _, q := range questions {
			f.step(q)
		}
	}
}

func (f *fixture) expectOutcome(q decisions.Question, state decisions.State, choice string) {
	f.t.Helper()
	if got := f.step(q); got != (decisions.Outcome{State: state, Choice: choice}) {
		f.t.Fatalf("decision on #%d = %+v, want %s %q", q.Target, got, state, choice)
	}
}

func (f *fixture) expectBatch(index int, keys ...string) {
	f.t.Helper()
	if len(f.asker.sends) <= index {
		f.t.Fatalf("sends = %+v, missing send %d", f.asker.sends, index)
	}
	batch := f.asker.sends[index]
	var got []string
	for i, item := range batch.Items {
		got = append(got, item.Key)
		if item.Position != i+1 {
			f.t.Errorf("item %s position = %d, want %d", item.Key, item.Position, i+1)
		}
	}
	if !slices.Equal(got, keys) {
		f.t.Fatalf("batch %s members = %v, want %v", batch.ID, got, keys)
	}
}

type phase struct{ to, cause string }

func (f *fixture) expectEvents(key controlplane.Key, want ...phase) {
	f.t.Helper()
	got, err := f.store.Events(f.t.Context(), key)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(got) != len(want) {
		f.t.Fatalf("events on %s = %+v, want %+v", key.ID, got, want)
	}
	from := ""
	for i, event := range got {
		if event.From != from || event.To != want[i].to || event.Cause != want[i].cause {
			f.t.Fatalf("event on %s = %+v, want %q → %+v", key.ID, event, from, want[i])
		}
		from = want[i].to
	}
}

func (f *fixture) expectComment(number, index int, kind, key string, excerpts ...string) {
	f.t.Helper()
	comments := f.gh.comments[number]
	if len(comments) <= index {
		f.t.Fatalf("comments on #%d = %+v, missing comment %d", number, comments, index)
	}
	body := comments[index].Body
	if got, ok := issues.MarkerKey(body, "seter", kind); !ok || got != key {
		f.t.Fatalf("comment marker = %q, %t, want %s %q in %s", got, ok, kind, key, body)
	}
	for _, excerpt := range excerpts {
		if !strings.Contains(body, excerpt) {
			f.t.Errorf("comment missing %q: %s", excerpt, body)
		}
	}
}

// An in-flight ask must settle at the deadline, including an escalation question.
func TestDeadlineTakesDefault(t *testing.T) {
	for _, tc := range []struct {
		name       string
		escalation decisions.Escalation
	}{{"ordinary", ""}, {"direction", decisions.EscalationDirection}} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.asker.script = func(decisions.Batch) []byte { return nil }
			q := question(1)
			q.Urgent = true
			q.Escalation = tc.escalation
			f.drive(q)
			f.expectOutcome(q, decisions.Pending, "")
			f.expectBatch(0, "1/classify/head")

			f.now = f.now.Add(time.Hour)
			f.drive(q)
			f.expectOutcome(q, decisions.Defaulted, "stop")
			f.expectComment(1, 0, "decision", "1/classify/head", "`classify`", q.Text, "`stop`", "`continue`", "2026-12-08T22:00:00Z", "#71")
			f.expectComment(1, 1, "decision-answer", "1/classify/head/default", "no usable answer by the deadline", "`stop`")
			approvals, err := f.store.List(t.Context(), controlplane.Approval)
			if err != nil || len(approvals) != 0 || len(f.gh.labels[1]) != 0 || len(f.gh.comments[1]) != 2 {
				t.Fatalf("deadline effects: approvals=%v labels=%v comments=%v err=%v", approvals, f.gh.labels, f.gh.comments, err)
			}
			f.expectEvents(controlplane.Key{Kind: controlplane.Decision, ID: "1/classify/head"},
				phase{"asked", "asked"}, phase{"waiting", "decision comment posted"}, phase{"sent", "batch batch/1/classify/head#1"},
				phase{"answering", "deadline"}, phase{"defaulted", "answer comment posted"})
		})
	}
}

// Absent labels cannot grant an Approval before it opens, or carry its grant
// forward to a different head.
func TestControllerOpensApprovalForOneHead(t *testing.T) {
	f := setup(t)
	key := controlplane.Key{Kind: controlplane.WorkItem, ID: "7"}
	if _, err := f.store.Write(t.Context(), key, controlplane.Change{Phase: "merge", Cause: "protected change"}); err != nil {
		t.Fatal(err)
	}
	type pass struct {
		state decisions.ApprovalState
		err   error
	}
	requests := make(chan decisions.ApprovalRequest, 1)
	passes := make(chan pass, 1)
	controller, err := controlplane.NewController(f.store, controlplane.WorkItem, time.Hour, func(ctx context.Context, observed controlplane.Key) (time.Duration, error) {
		if observed != key {
			return 0, fmt.Errorf("unexpected work item %v", observed)
		}
		select {
		case r := <-requests:
			state, after, err := f.decisions.Approve(ctx, r)
			passes <- pass{state, err}
			return after, err
		default:
			return 0, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	step := func(r decisions.ApprovalRequest, want decisions.ApprovalState, wantErr error) {
		t.Helper()
		requests <- r
		controller.Enqueue(key)
		select {
		case got := <-passes:
			if got.state != want || !errors.Is(got.err, wantErr) {
				t.Fatalf("approval pass = %+v, want %s, %v", got, want, wantErr)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	r := decisions.ApprovalRequest{Action: decisions.ActionMergeProtectedSection, Number: 7, Head: "h1", Requester: "merge", Quote: "Change the goal."}
	step(r, decisions.Pending, nil)
	step(r, decisions.Pending, nil)
	f.expectComment(7, 0, "approval", "7/merge-protected-section/h1", "protected section", "`h1`", "Change the goal.")
	if len(f.gh.labels[7]) != 0 {
		t.Fatal("label was added in the same step as the statement")
	}

	f.gh.failLabel = true
	step(r, decisions.Pending, errWrite)
	first := controlplane.Key{Kind: controlplane.Approval, ID: "7/merge-protected-section/h1"}
	f.expectEvents(first, phase{"requested", "requested"})
	if len(f.gh.labels[7]) != 0 {
		t.Fatal("failed EnsureLabel left a label")
	}
	step(r, decisions.Pending, nil)
	step(r, decisions.Pending, nil)
	if !slices.Equal(f.gh.labels[7], []string{actionLabel}) || !slices.Equal(f.gh.writes, []string{"comment", "label"}) {
		t.Fatalf("approval writes = %v, labels = %v", f.gh.writes, f.gh.labels)
	}
	delete(f.gh.labels, 7)
	step(r, decisions.Granted, nil)
	f.expectEvents(first, phase{"requested", "requested"}, phase{"open", "action-needed label set"}, phase{"granted", "label removed"})

	r.Head = "h2"
	for range 4 {
		step(r, decisions.Pending, nil)
	}
	f.expectComment(7, 1, "approval", "7/merge-protected-section/h2", "`h2`")
	f.expectEvents(controlplane.Key{Kind: controlplane.Approval, ID: "7/merge-protected-section/h2"},
		phase{"requested", "requested"}, phase{"open", "action-needed label set"})
	if !slices.Equal(f.gh.labels[7], []string{actionLabel}) || !slices.Equal(f.gh.writes, []string{"comment", "label", "comment", "label"}) {
		t.Fatalf("new head writes = %v, labels = %v", f.gh.writes, f.gh.labels)
	}
}

// A maintainer answer is usable only for a question in the escalation set.
func TestMaintainerAnswer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		escalation decisions.Escalation
	}{{"ordinary", ""}, {"access", decisions.EscalationAccess}} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.asker.script = func(decisions.Batch) []byte {
				return []byte("{\"Kind\":\"result\",\"Result\":{\"answers\":[{\"item\":\"1\",\"answer\":\"maintainer\",\"reason\":\"Needs ```external access``` @owner/repo#1.\"}]}}\n{\"Kind\":\"end\",\"End\":\"done\"}")
			}
			q := question(1)
			q.Urgent = true
			q.Escalation = tc.escalation
			f.drive(q)

			key := controlplane.Key{Kind: controlplane.Decision, ID: "1/classify/head"}
			history := []phase{{"asked", "asked"}, {"waiting", "decision comment posted"}, {"sent", "batch batch/1/classify/head#1"}}
			if tc.escalation == "" {
				f.expectOutcome(q, decisions.Defaulted, "stop")
				f.expectComment(1, 1, "decision-answer", "1/classify/head/default", "answer was unusable", "`stop`")
				if !slices.Equal(f.gh.writes, []string{"comment", "comment"}) || len(f.gh.labels[1]) != 0 {
					t.Fatalf("ordinary question writes = %v, labels = %v", f.gh.writes, f.gh.labels)
				}
				f.expectEvents(key, append(history, phase{"answering", "unusable"}, phase{"defaulted", "answer comment posted"})...)
				return
			}
			f.expectOutcome(q, decisions.Escalated, "maintainer")
			f.expectComment(1, 1, "decision-answer", "1/classify/head/batch/1/classify/head#1", "The decision attempt", "````\nNeeds ```external access``` @owner/repo#1.\n````")
			f.expectComment(1, 2, "action-needed", "1/classify/head", "requires a credential", actionLabel)
			if !slices.Equal(f.gh.writes, []string{"comment", "comment", "comment", "label"}) || !slices.Equal(f.gh.labels[1], []string{actionLabel}) {
				t.Fatalf("escalation writes = %v, labels = %v", f.gh.writes, f.gh.labels)
			}
			f.expectEvents(key, append(history, phase{"answering", "answer batch/1/classify/head#1"},
				phase{"escalating", "maintainer"}, phase{"escalated", "action-needed label set"})...)
		})
	}
}

// Arrival alone must not dispatch an ask, and one context cannot fill another batch.
func TestBatchWindowSeparatesKindAndContext(t *testing.T) {
	f := setup(t)
	f.asker.script = func(decisions.Batch) []byte { return nil }
	a, b, c, other, otherKind := question(1), question(2), question(3), question(4), question(5)
	other.Context = "next"
	otherKind.Kind = "scope"
	f.arrive(a)
	f.now = f.now.Add(time.Minute)
	f.arrive(b, c, other, otherKind)
	f.now = f.now.Add(9*time.Minute - time.Nanosecond)
	f.drive(a, b, c, other, otherKind)
	if len(f.asker.sends) != 0 {
		t.Fatalf("sent before the window elapsed: %+v", f.asker.sends)
	}

	f.now = f.now.Add(time.Nanosecond)
	f.drive(a, b, c, other, otherKind)
	if len(f.asker.sends) != 1 {
		t.Fatalf("after the first window, sends = %+v", f.asker.sends)
	}
	f.expectBatch(0, "1/classify/head", "2/classify/head", "3/classify/head")

	f.now = f.now.Add(time.Minute)
	f.drive(a, b, c, other, otherKind)
	if len(f.asker.sends) != 3 {
		t.Fatalf("after all windows, sends = %+v", f.asker.sends)
	}
	f.expectBatch(1, "4/classify/head")
	f.expectBatch(2, "5/classify/head")
}

// Eight members trigger a send inside the window and the ninth waits.
func TestBatchSizeTriggersSend(t *testing.T) {
	f := setup(t)
	f.asker.script = func(decisions.Batch) []byte { return nil }
	var group []decisions.Question
	for i := 1; i <= 7; i++ {
		group = append(group, question(i))
	}
	f.arrive(group...)
	f.drive(group...)
	if len(f.asker.sends) != 0 {
		t.Fatalf("sent fewer than eight before the window elapsed: %+v", f.asker.sends)
	}

	group = append(group, question(8), question(9))
	f.arrive(group[7:]...)
	f.drive(group...)
	if len(f.asker.sends) != 1 {
		t.Fatalf("sends with nine waiting = %+v", f.asker.sends)
	}
	f.expectBatch(0, "1/classify/head", "2/classify/head", "3/classify/head", "4/classify/head",
		"5/classify/head", "6/classify/head", "7/classify/head", "8/classify/head")
}

// An urgent question skips the window without drawing in its peers.
func TestUrgentAskGoesAlone(t *testing.T) {
	f := setup(t)
	a, urgent := question(1), question(2)
	urgent.Urgent = true
	f.arrive(a, urgent)
	f.drive(a, urgent)
	if len(f.asker.sends) != 1 {
		t.Fatalf("urgent sends = %+v", f.asker.sends)
	}
	f.expectBatch(0, "2/classify/head")
	f.expectOutcome(a, decisions.Pending, "")
	f.expectOutcome(urgent, decisions.Answered, "continue")
}

// Reject a template example that the role validator or Decision parser cannot use.
func TestDecisionTemplateExampleSettles(t *testing.T) {
	template, err := roles.Load(roles.DecisionRole)
	if err != nil {
		t.Fatal(err)
	}
	_, example, _ := strings.Cut(template.Body, "```json\n")
	result, _, _ := strings.Cut(example, "\n```")
	if err := template.Validate([]byte(result), roles.Context{}); err != nil {
		t.Fatal(err)
	}
	f := setup(t)
	f.asker.script = func(decisions.Batch) []byte {
		return fmt.Appendf(nil, "{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\"}", result)
	}
	q := question(7)
	q.Urgent = true
	f.drive(q)
	f.expectOutcome(q, decisions.Answered, "continue")
	f.expectComment(7, 1, "decision-answer", "7/classify/head/batch/7/classify/head#1", "The recorded checks support continuing.")
}

// An invalid or duplicated answer must re-ask only the affected item.
func TestOnlyUnusableItemIsAskedAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		middle string
	}{
		{"outside options", `{"item":"2","answer":"unknown","reason":"Wrong choice."}`},
		{"duplicate item", `{"item":"2","answer":"stop","reason":"One."},{"item":"2","answer":"continue","reason":"Two."}`},
		{"invalid reason", `{"item":"2","answer":"continue","reason":"First line\nSecond line"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.asker.script = func(b decisions.Batch) []byte {
				if len(b.Items) == 1 {
					return []byte(usable)
				}
				return []byte(`{"Kind":"result","Result":{"answers":[{"item":"1","answer":"continue","reason":"One."},` +
					tc.middle + `,{"item":"3","answer":"stop","reason":"Three."}]}}
{"Kind":"end","End":"done"}`)
			}
			a, b, c := question(1), question(2), question(3)
			f.arrive(a, b, c)
			f.now = f.now.Add(10 * time.Minute)
			f.drive(a, b, c)

			if len(f.asker.sends) != 2 || len(f.asker.batches) != 2 {
				t.Fatalf("sends = %+v", f.asker.sends)
			}
			f.expectBatch(0, "1/classify/head", "2/classify/head", "3/classify/head")
			f.expectBatch(1, "2/classify/head")
			f.expectOutcome(a, decisions.Answered, "continue")
			f.expectOutcome(b, decisions.Answered, "continue")
			f.expectOutcome(c, decisions.Answered, "stop")
			f.expectComment(2, 1, "decision-answer", "2/classify/head/batch/2/classify/head#2", "The checks support it.")
			f.expectEvents(controlplane.Key{Kind: controlplane.Decision, ID: "2/classify/head"},
				phase{"asked", "asked"}, phase{"waiting", "decision comment posted"}, phase{"sent", "batch batch/1/classify/head#1"},
				phase{"waiting", "unusable, re-asked alone"}, phase{"sent", "batch batch/2/classify/head#2"},
				phase{"answering", "answer batch/2/classify/head#2"}, phase{"answered", "answer comment posted"})
		})
	}
}

// An ended attempt with no result re-asks its members, and a second failure
// uses each member's default instead of opening another ask.
func TestNoResultReasksEachMemberThenDefaults(t *testing.T) {
	f := setup(t)
	f.asker.script = func(decisions.Batch) []byte {
		return []byte("{\"Kind\":\"session\",\"Session\":\"failed-session\"}\n{\"Kind\":\"end\",\"End\":\"failed\"}")
	}
	a, b := question(1), question(2)
	f.arrive(a, b)
	f.now = f.now.Add(10 * time.Minute)
	f.drive(a, b)
	if len(f.asker.sends) != 3 {
		t.Fatalf("sends after resultless attempts = %+v", f.asker.sends)
	}
	f.expectBatch(0, "1/classify/head", "2/classify/head")
	reasked := make(map[string]bool)
	for _, batch := range f.asker.sends[1:] {
		if len(batch.Items) != 1 || batch.Items[0].Position != 1 {
			t.Fatalf("expected a lone retry, got %+v", batch)
		}
		reasked[batch.Items[0].Key] = true
	}
	if !reasked["1/classify/head"] || !reasked["2/classify/head"] {
		t.Fatalf("retried items = %v", reasked)
	}
	for i, q := range []decisions.Question{a, b} {
		f.expectOutcome(q, decisions.Defaulted, "stop")
		key := fmt.Sprintf("%d/classify/head", i+1)
		f.expectComment(q.Target, 1, "decision-answer", key+"/default", "answer was unusable", "`stop`")
		f.expectEvents(controlplane.Key{Kind: controlplane.Decision, ID: key},
			phase{"asked", "asked"}, phase{"waiting", "decision comment posted"}, phase{"sent", "batch batch/1/classify/head#1"},
			phase{"waiting", "unusable, re-asked alone"}, phase{"sent", "batch batch/" + key + "#2"},
			phase{"answering", "unusable"}, phase{"defaulted", "answer comment posted"})
	}
}

// An intent without a checkpoint must find the earlier create, and terminal
// reconciles must keep the same effects across a store reopen.
func TestRepeatAfterLostResponseAndReopen(t *testing.T) {
	f := setup(t)
	a, b := question(1), question(2)
	f.step(a)
	f.gh.loseCreate = true
	outcome, delay, err := f.decisions.Settle(t.Context(), a)
	if err != nil || outcome.State != decisions.Pending || delay <= 0 {
		t.Fatalf("lost create = %+v, %v, %v", outcome, delay, err)
	}
	f.expectComment(1, 0, "decision", "1/classify/head")
	f.now = f.now.Add(delay)
	f.step(a)
	if len(f.gh.comments[1]) != 1 {
		t.Fatalf("retry wrote another decision comment: %+v", f.gh.comments[1])
	}

	f.arrive(b)
	f.now = f.now.Add(10 * time.Minute)
	f.step(a) // seal both items
	f.step(a) // associate the first item
	f.step(b) // associate the second item
	f.asker.script = func(decisions.Batch) []byte {
		return []byte(`{"Kind":"result","Result":{"answers":[{"item":"1","answer":"continue","reason":"One."},{"item":"2","answer":"stop","reason":"Two."}]}}
{"Kind":"end","End":"done"}`)
	}
	errs := make(chan error, 2)
	for _, q := range []decisions.Question{a, b} {
		go func() {
			_, _, err := f.decisions.Settle(t.Context(), q)
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil && !errors.Is(err, controlplane.ErrConflict) {
			t.Fatal(err)
		}
	}
	if len(f.asker.batches) != 1 {
		t.Fatalf("competing passes dispatched different batches: %+v", f.asker.batches)
	}
	f.drive(a, b)
	f.expectOutcome(a, decisions.Answered, "continue")
	f.expectOutcome(b, decisions.Answered, "stop")
	key := controlplane.Key{Kind: controlplane.Decision, ID: "1/classify/head"}
	events, err := f.store.Events(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	sends := len(f.asker.sends)
	if len(f.gh.comments[1]) != 2 || len(f.gh.comments[2]) != 2 {
		t.Fatalf("settled comments = %+v", f.gh.comments)
	}

	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	for range 10 {
		f.expectOutcome(a, decisions.Answered, "continue")
		f.expectOutcome(b, decisions.Answered, "stop")
	}
	after, err := f.store.Events(t.Context(), key)
	if err != nil || !slices.Equal(events, after) || len(f.gh.comments[1]) != 2 || len(f.gh.comments[2]) != 2 || len(f.asker.sends) != sends {
		t.Fatalf("after reopen: events=%+v comments=%+v sends=%+v err=%v", after, f.gh.comments, f.asker.sends, err)
	}
}

// A caller cannot bypass the fixed answer set or omit the deadline.
func TestSettleRejectsInvalidQuestion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*decisions.Question)
	}{
		{"maintainer option", func(q *decisions.Question) { q.Options = append(q.Options, "maintainer") }},
		{"default outside options", func(q *decisions.Question) { q.Default = "unknown" }},
		{"zero deadline", func(q *decisions.Question) { q.Deadline = 0 }},
		{"malformed rule", func(q *decisions.Question) { q.Rule = "not/a-rule" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			q := question(1)
			tc.change(&q)
			if _, _, err := f.decisions.Settle(t.Context(), q); err == nil {
				t.Fatal("accepted invalid question")
			}
			keys, err := f.store.List(t.Context(), controlplane.Decision)
			if err != nil || len(keys) != 0 || len(f.gh.writes) != 0 {
				t.Fatalf("invalid question caused effects: keys=%v writes=%v err=%v", keys, f.gh.writes, err)
			}
		})
	}
}

// A lookup must keep waiting for its own comment and retire a stray whose
// checkpoint belongs to a different Decision on the same issue.
func TestSettleRetiresStrayFromOtherDecision(t *testing.T) {
	f := setup(t)
	a := question(1)
	a.Urgent = true
	f.arrive(a)
	f.drive(a)
	f.expectOutcome(a, decisions.Answered, "continue")
	owner := controlplane.Key{Kind: controlplane.Decision, ID: "1/classify/head"}
	f.expectComment(1, 1, "decision-answer", owner.ID+"/batch/1/classify/head#1")
	answer := f.gh.comments[1][1]

	stray, err := f.gh.CreateComment(t.Context(), 1, answer.Body)
	if err != nil {
		t.Fatal(err)
	}
	b := question(1)
	b.Cause = "different-head"
	f.step(b)
	f.gh.loseCreate = true
	f.gh.hiddenID = f.gh.lastID + 1
	f.gh.hideFor = 2
	for range 3 {
		outcome, after, err := f.decisions.Settle(t.Context(), b)
		if err != nil || outcome.State != decisions.Pending || after < 8*time.Second {
			t.Fatalf("waiting for comment = %+v, %v, %v", outcome, after, err)
		}
		f.now = f.now.Add(after)
	}
	f.step(b)
	if got := f.gh.comments[1]; len(got) != 3 || got[1] != answer || got[2].ID != f.gh.hiddenID {
		t.Fatalf("comments after lookup = %+v", got)
	}
	events, err := f.store.Events(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	if event := events[len(events)-1]; event.From != "answered" || event.To != "answered" ||
		!strings.HasPrefix(event.Cause, fmt.Sprintf("stray decision-answer comment %d retired ", stray)) ||
		!strings.HasSuffix(event.Cause, " after intent") {
		t.Fatalf("stray retirement event = %+v", event)
	}
}

// A granted Approval still requeues due observations until its watch expires.
func TestGrantedApprovalWatchesForStrays(t *testing.T) {
	f := setup(t)
	r := decisions.ApprovalRequest{Action: decisions.ActionMergeProtectedSection, Number: 7, Head: "h1", Requester: "merge", Quote: "Change the goal."}
	step := func(want decisions.ApprovalState) time.Duration {
		t.Helper()
		state, after, err := f.decisions.Approve(t.Context(), r)
		if err != nil || state != want {
			t.Fatalf("approval = %s, %v, %v, want %s", state, after, err, want)
		}
		return after
	}
	step(decisions.Pending)
	f.gh.loseCreate = true
	f.gh.hiddenID = 1
	f.gh.hideFor = 5
	for range 5 {
		f.now = f.now.Add(step(decisions.Pending))
	}
	step(decisions.Pending) // repeat and checkpoint
	step(decisions.Pending) // open the approval
	delete(f.gh.labels, 7)
	after := step(decisions.Granted)
	if after < 4*time.Minute || after > 5*time.Minute || len(f.gh.comments[7]) != 2 {
		t.Fatalf("granted watch delay %s, comments %+v", after, f.gh.comments[7])
	}
	f.now = f.now.Add(after)
	after = step(decisions.Granted)
	if after <= 0 || len(f.gh.comments[7]) != 1 || f.gh.comments[7][0].ID != 2 {
		t.Fatalf("after watch lookup: delay %s, comments %+v", after, f.gh.comments[7])
	}
	f.now = f.now.Add(time.Hour)
	if after := step(decisions.Granted); after != 0 {
		t.Fatalf("expired watch delay = %s", after)
	}
}

func holdRequest() decisions.HoldRequest {
	return decisions.HoldRequest{Number: 7, Category: decisions.HoldSpend, Cause: "0", What: "$6.00 against its cap of $5.00."}
}

// holdPass runs one Hold pass and moves the clock past its requeue delay.
func (f *fixture) holdPass(r decisions.HoldRequest) decisions.HoldState {
	f.t.Helper()
	state, after, err := f.decisions.Hold(f.t.Context(), r)
	if err != nil {
		f.t.Fatal(err)
	}
	f.now = f.now.Add(after)
	return state
}

// raiseHold runs passes until the hold stops writing, and returns its state.
func (f *fixture) raiseHold(r decisions.HoldRequest) decisions.HoldState {
	f.t.Helper()
	var state decisions.HoldState
	for range 12 {
		state = f.holdPass(r)
	}
	return state
}

func (f *fixture) expectTargets(want ...string) {
	f.t.Helper()
	if !slices.Equal(f.gh.targets, want) {
		f.t.Fatalf("writes = %v, want %v", f.gh.targets, want)
	}
}

func pointers(f *fixture, number int) []decisions.Comment {
	var found []decisions.Comment
	for _, c := range f.gh.comments[number] {
		if _, ok := issues.MarkerKey(c.Body, "seter", "action-needed-hold-pointer"); ok {
			found = append(found, c)
		}
	}
	return found
}

// Polling must not create a missing hold or require callers to reconstruct
// the request for a recorded hold.
func TestPollHold(t *testing.T) {
	f := setup(t)
	r := decisions.HoldRequest{
		Number: 7, Category: decisions.HoldStop, Cause: "attempt",
		Heading: "The attempt stopped", What: "The brief was too large.",
		Why: "The triage lease cannot be sent.", Steps: "Leave guidance on the issue.",
	}
	poll := func(want decisions.HoldState) time.Duration {
		t.Helper()
		state, after, err := f.decisions.PollHold(t.Context(), r.Number, r.Category, r.Cause)
		if err != nil || state != want {
			t.Fatalf("poll = %q, %v, %v, want %q", state, after, err, want)
		}
		f.now = f.now.Add(after)
		return after
	}
	if after := poll(decisions.Held); after != 0 {
		t.Fatalf("missing hold poll delay = %v", after)
	}
	holds, err := decisions.ListHolds(t.Context(), f.store)
	if err != nil || len(holds) != 0 {
		t.Fatalf("poll of missing hold left rows: %+v, error %v", holds, err)
	}
	f.expectTargets()

	f.holdPass(r)
	for range 12 {
		poll(decisions.Held)
	}
	f.expectTargets("comment:7", "label:7")
	if !strings.Contains(f.gh.comments[7][0].Body, r.What) {
		t.Fatalf("hold statement = %s", f.gh.comments[7][0].Body)
	}
	delete(f.gh.labels, r.Number)
	poll(decisions.Released)
	holds, err = decisions.ListHolds(t.Context(), f.store)
	if err != nil || len(holds) != 1 || holds[0].Phase != string(decisions.Released) || holds[0].Released.IsZero() {
		t.Fatalf("released holds = %+v, error %v", holds, err)
	}
	f.expectTargets("comment:7", "label:7")
}

// A hold on an issue with an open pull request labels both, posts the
// statement on the issue and one pointer on the pull request, and does so
// once however often the pass repeats.
func TestHoldLabelsAndPointsAtOpenPullRequest(t *testing.T) {
	f := setup(t)
	f.gh.openPR = map[int]int{7: 70}
	r := holdRequest()
	// Raise-time writes go to the pull request open at the raise, not to
	// whichever one is open on a later pass.
	f.holdPass(r)
	f.gh.openPR[7] = 71
	if state := f.raiseHold(r); state != decisions.Held {
		t.Fatalf("hold = %s", state)
	}
	f.expectTargets("comment:7", "comment:70", "label:7", "label:70")
	statement := f.gh.comments[7][0]
	f.expectComment(7, 0, "action-needed-hold", "hold/7/spend/0", "remove the `seter/action-needed` label from this issue and from #70")
	f.expectComment(70, 0, "action-needed-hold-pointer", "hold/7/spend/0",
		"## Action needed on #7: work item reached its spend cap",
		"[the statement on #7]("+statement.URL+")",
		"remove the `seter/action-needed` label from this pull request and from #7.")
	for number, labels := range map[int][]string{7: {actionLabel}, 70: {actionLabel}} {
		if !slices.Equal(f.gh.labels[number], labels) {
			t.Fatalf("labels on #%d = %v", number, f.gh.labels[number])
		}
	}

	// A restart repeats nothing either.
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	f.raiseHold(r)
	f.expectTargets("comment:7", "comment:70", "label:7", "label:70")
}

// A pointer whose creation response was lost is found again, not posted twice.
func TestHoldPointerSurvivesLostCreate(t *testing.T) {
	f := setup(t)
	f.gh.openPR = map[int]int{7: 70}
	r := holdRequest()
	for len(f.gh.comments[7]) == 0 {
		f.holdPass(r)
	}
	f.gh.loseCreate = true
	f.raiseHold(r)
	if got := pointers(f, 70); len(got) != 1 {
		t.Fatalf("pointers after lost response = %+v", got)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	f.raiseHold(r)
	if got := pointers(f, 70); len(got) != 1 || len(f.gh.comments[7]) != 1 {
		t.Fatalf("pointers after reopen = %+v, comments on the issue = %+v", got, f.gh.comments[7])
	}
	if !slices.Equal(f.gh.labels[70], []string{actionLabel}) {
		t.Fatalf("labels on the pull request = %v", f.gh.labels[70])
	}
}

// The pointer links the statement, so nothing is posted before the statement
// can be listed.
func TestHoldPointerWaitsForStatement(t *testing.T) {
	f := setup(t)
	f.gh.openPR = map[int]int{7: 70}
	r := holdRequest()
	for len(f.gh.comments[7]) == 0 {
		f.holdPass(r)
	}
	f.gh.hiddenID, f.gh.hideFor = f.gh.comments[7][0].ID, 1
	// The miss is an error, so the controller backs off rather than polling
	// every millisecond.
	if _, after, err := f.decisions.Hold(t.Context(), r); err == nil || after != 0 {
		t.Fatalf("hold while the statement is not listed = %v, %v", after, err)
	}
	if len(f.gh.comments[70]) != 0 {
		t.Fatalf("pointer posted while the statement was not listed: %+v", f.gh.comments[70])
	}
	f.raiseHold(r)
	f.expectTargets("comment:7", "comment:70", "label:7", "label:70")
}

// Either label holds the item, and only the removal of both releases it.
func TestHoldReleasesWhenNeitherCarriesLabel(t *testing.T) {
	for _, first := range []int{7, 70} {
		second := 77 - first
		t.Run(fmt.Sprintf("#%d first", first), func(t *testing.T) {
			f := setup(t)
			f.gh.openPR = map[int]int{7: 70}
			r := holdRequest()
			f.raiseHold(r)
			delete(f.gh.labels, first)
			if state := f.raiseHold(r); state != decisions.Held {
				t.Fatalf("hold with only #%d labelled = %s", second, state)
			}
			delete(f.gh.labels, second)
			if state := f.holdPass(r); state != decisions.Released {
				t.Fatalf("hold with neither labelled = %s", state)
			}
			f.expectTargets("comment:7", "comment:70", "label:7", "label:70")
		})
	}
}

// Reject stamping the raise time or moving the release time on later passes.
func TestHoldRecordsReleaseTime(t *testing.T) {
	f := setup(t)
	r := holdRequest()
	check := func(want time.Time) {
		t.Helper()
		holds, err := decisions.ListHolds(t.Context(), f.store)
		if err != nil || len(holds) != 1 || !holds[0].Released.Equal(want) {
			t.Fatalf("holds = %+v, want one with release time %v (error %v)", holds, want, err)
		}
	}
	if state := f.raiseHold(r); state != decisions.Held {
		t.Fatalf("hold with label = %s", state)
	}
	check(time.Time{})
	delete(f.gh.labels, r.Number)
	released := f.now
	if state := f.holdPass(r); state != decisions.Released {
		t.Fatalf("hold after label removal = %s", state)
	}
	check(released)
	f.now = f.now.Add(time.Second)
	f.holdPass(r)
	check(released)
}

// An exact-case label check would release the hold while the label still exists.
func TestHoldRecognizesActionLabelInDifferentCase(t *testing.T) {
	f := setup(t)
	f.gh.openPR = map[int]int{7: 70}
	label := strings.ToUpper(actionLabel)
	f.gh.labels[7] = []string{label}
	f.gh.labels[70] = []string{label}
	r := holdRequest()
	f.raiseHold(r)
	f.expectTargets("comment:7", "comment:70")
	if state := f.holdPass(r); state != decisions.Held {
		t.Fatalf("hold with both labels present = %s, want held", state)
	}
	delete(f.gh.labels, 7)
	if state := f.holdPass(r); state != decisions.Held {
		t.Fatalf("hold with only the pull request labelled = %s, want held", state)
	}
	delete(f.gh.labels, 70)
	if state := f.holdPass(r); state != decisions.Released {
		t.Fatalf("hold after both labels were removed = %s, want released", state)
	}
}

// The covered pull request stays held after closing, and a label the
// maintainer puts on a later open pull request also holds.
func TestHoldReadsTheCurrentOpenPullRequest(t *testing.T) {
	t.Run("closed", func(t *testing.T) {
		f := setup(t)
		f.gh.openPR = map[int]int{7: 70}
		r := holdRequest()
		f.holdPass(r)
		delete(f.gh.openPR, 7)
		f.raiseHold(r)
		f.expectTargets("comment:7", "comment:70", "label:7", "label:70")
		delete(f.gh.labels, 7)
		if state := f.holdPass(r); state != decisions.Held {
			t.Fatalf("hold with the closed pull request still labelled = %s", state)
		}
		f.gh.removeLabel(70)
		if state := f.holdPass(r); state != decisions.Released {
			t.Fatalf("hold after the pull request's label was removed = %s", state)
		}
	})
	t.Run("cycle with replacement", func(t *testing.T) {
		f := setup(t)
		f.gh.openPR = map[int]int{7: 70}
		cycle := issues.Cycle[int]{Members: []int{7}, Edges: [][2]int{{7, 7}}}
		r := decisions.HoldRequest{Number: 7, Category: decisions.HoldDependencyCycle, Cause: "self-cycle", Cycle: &cycle}
		if !f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{
			7: {Waiting: true, Raise: r.Cause, Cycle: cycle},
		}) {
			t.Fatal("could not record the dependency cycle")
		}
		f.raiseHold(r)
		f.gh.openPR[7] = 71
		delete(f.gh.labels, 7)
		if state := f.holdPass(r); state != decisions.Held {
			t.Fatalf("hold with an unlabelled replacement = %s, want held", state)
		}
		f.gh.labels[71] = []string{actionLabel}
		f.gh.removeLabel(70)
		if state := f.raiseHold(r); state != decisions.Held {
			t.Fatalf("hold with the label on a later pull request = %s", state)
		}
		delete(f.gh.labels, 71)
		if state := f.holdPass(r); state != decisions.Released {
			t.Fatalf("hold with no label = %s", state)
		}
		f.expectTargets("comment:7", "comment:70", "label:7", "label:70")
	})
	t.Run("missing", func(t *testing.T) {
		f := setup(t)
		f.gh.openPR = map[int]int{7: 70}
		r := holdRequest()
		f.raiseHold(r)
		delete(f.gh.openPR, 7)
		delete(f.gh.labels, 7)
		unavailable := &ghapi.StatusError{Status: http.StatusServiceUnavailable}
		f.gh.labelErrors = map[int]error{70: unavailable}
		if state, _, err := f.decisions.Hold(t.Context(), r); state != decisions.Held || !errors.Is(err, unavailable) {
			t.Fatalf("failed read returned %s, %v, want held with the read error", state, err)
		}
		delete(f.gh.labels, 70)
		f.gh.labelErrors[70] = &ghapi.StatusError{Status: http.StatusNotFound}
		if state := f.holdPass(r); state != decisions.Released {
			t.Fatalf("hold with no recorded pull request = %s, want released", state)
		}
	})
}

// With no open pull request the hold touches the issue only.
func TestHoldWithoutPullRequestLabelsIssueOnly(t *testing.T) {
	f := setup(t)
	r := holdRequest()
	if state := f.raiseHold(r); state != decisions.Held {
		t.Fatalf("hold = %s", state)
	}
	f.expectTargets("comment:7", "label:7")
	body := f.gh.comments[7][0].Body
	if !strings.Contains(body, "**Then** remove the `seter/action-needed` label to release the item and count its spend afresh.") {
		t.Fatalf("statement = %s", body)
	}
	delete(f.gh.labels, 7)
	if state := f.holdPass(r); state != decisions.Released {
		t.Fatalf("hold after the label was removed = %s", state)
	}
}

// An approval on an issue with an open pull request is granted once neither
// carries the label.
func TestApprovalPointsAtOpenPullRequest(t *testing.T) {
	f := setup(t)
	f.gh.openPR = map[int]int{7: 70}
	r := decisions.ApprovalRequest{Action: decisions.ActionMergeProtectedSection, Number: 7, Head: "h1", Requester: "merge", Quote: "Change the goal."}
	pass := func() decisions.ApprovalState {
		t.Helper()
		state, after, err := f.decisions.Approve(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(after)
		return state
	}
	for range 12 {
		if state := pass(); state != decisions.Pending {
			t.Fatalf("approval = %s", state)
		}
	}
	f.expectTargets("comment:7", "comment:70", "label:7", "label:70")
	f.expectComment(70, 0, "approval-pointer", "7/merge-protected-section/h1",
		"## Action needed on #7: approval to merge a change to a protected section",
		"[the statement on #7]("+f.gh.comments[7][0].URL+")")
	delete(f.gh.labels, 7)
	if state := pass(); state != decisions.Pending {
		t.Fatalf("approval with the pull request still labelled = %s", state)
	}
	delete(f.gh.labels, 70)
	if state := pass(); state != decisions.Granted {
		t.Fatalf("approval with neither labelled = %s", state)
	}
}

type labelGateFixture struct {
	*fixture
	cause string
	step  func(context.Context, string) (bool, time.Duration, error)
}

func testLabelGates(t *testing.T, run func(*labelGateFixture)) {
	t.Helper()
	for _, kind := range []string{"hold", "approval"} {
		t.Run(kind, func(t *testing.T) {
			run(setupLabelGate(t, kind))
		})
	}
}

func setupLabelGate(t *testing.T, kind string) *labelGateFixture {
	f := setup(t)
	f.gh.openPR = map[int]int{7: 70}
	g := &labelGateFixture{fixture: f, cause: "first"}
	if kind == "hold" {
		g.step = func(ctx context.Context, cause string) (bool, time.Duration, error) {
			r := holdRequest()
			r.Cause = cause
			state, after, err := f.decisions.Hold(ctx, r)
			return state == decisions.Released, after, err
		}
	} else {
		g.step = func(ctx context.Context, head string) (bool, time.Duration, error) {
			state, after, err := f.decisions.Approve(ctx, decisions.ApprovalRequest{
				Action: decisions.ActionMergeProtectedSection, Number: 7, Head: head, Requester: "merge", Quote: "Change the goal.",
			})
			return state == decisions.Granted, after, err
		}
	}
	return g
}

func (g *labelGateFixture) pass(wantFinished bool) {
	g.t.Helper()
	finished, after, err := g.step(g.t.Context(), g.cause)
	if err != nil || finished != wantFinished {
		g.t.Fatalf("gate finished = %v, error %v, want finished = %v", finished, err, wantFinished)
	}
	g.now = g.now.Add(after)
}

func (g *labelGateFixture) raise() {
	g.t.Helper()
	for range 12 {
		g.pass(false)
	}
}

func (g *labelGateFixture) postTo(number int) {
	g.t.Helper()
	for range 12 {
		if len(g.gh.comments[number]) != 0 {
			return
		}
		g.pass(false)
	}
	g.t.Fatalf("no statement or pointer posted to #%d", number)
}

// Reject treating a covered pull request as absent when it ceases to be open,
// or treating an unrelated closed pull request's label as a hold.
func TestLabelGateCoversOnlyRecordedAndOpenPullRequests(t *testing.T) {
	for _, previous := range []bool{false, true} {
		t.Run(fmt.Sprintf("already closed at raise=%t", previous), func(t *testing.T) {
			testLabelGates(t, func(g *labelGateFixture) {
				if previous {
					delete(g.gh.openPR, 7)
					g.gh.addLabel(70, actionLabel)
				}
				g.raise()
				delete(g.gh.openPR, 7)
				g.gh.removeLabel(7)
				if !previous {
					g.pass(false)
					g.gh.removeLabel(70)
				}
				g.pass(true)
			})
		})
	}
}

// Reject re-adding either label on retry, including when the other label's
// write keeps failing or neither write was checkpointed in the store.
func TestLabelGateHonorsRemovalDuringRaise(t *testing.T) {
	for _, failed := range []int{7, 70} {
		t.Run(fmt.Sprintf("write to #%d keeps failing", failed), func(t *testing.T) {
			testLabelGates(t, func(g *labelGateFixture) {
				other := 77 - failed
				if failed == 7 {
					g.gh.addLabel(70, strings.ToUpper(actionLabel))
				}
				g.gh.failLabelOn = failed
				g.postTo(70)
				for range 2 {
					if _, _, err := g.step(g.t.Context(), g.cause); !errors.Is(err, errWrite) {
						g.t.Fatalf("raise error = %v, want label write failure", err)
					}
				}
				g.gh.now = g.gh.now.Add(time.Second)
				g.gh.removeLabel(other)
				g.pass(false)
				g.pass(true)
				if failed == 7 {
					g.expectTargets("comment:7", "comment:70")
				} else {
					g.expectTargets("comment:7", "comment:70", "label:7")
				}
			})
		})
	}
	for _, both := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost store write, both labels removed=%t", both), func(t *testing.T) {
			testLabelGates(t, func(g *labelGateFixture) {
				g.postTo(70)
				ctx, cancel := context.WithCancel(g.t.Context())
				defer cancel()
				g.gh.afterLabel = func(number int) {
					if number == 70 {
						cancel()
					}
				}
				if _, _, err := g.step(ctx, g.cause); !errors.Is(err, context.Canceled) {
					g.t.Fatalf("raise error = %v, want canceled store write", err)
				}
				g.gh.removeLabel(7)
				if both {
					g.gh.removeLabel(70)
				}
				g.pass(false)
				if !both {
					g.pass(false)
					g.gh.removeLabel(70)
				}
				g.pass(true)
				g.expectTargets("comment:7", "comment:70", "label:7", "label:70")

				g.gh.afterLabel = nil
				g.gh.now = g.gh.now.Add(time.Second)
				g.cause = "second"
				g.raise()
				g.expectTargets("comment:7", "comment:70", "label:7", "label:70", "comment:7", "comment:70", "label:7", "label:70")
			})
		})
	}
}

// Reject local-clock comparisons, comparing PR removals with the pointer's
// time, and ordering a tie by timestamp or comment ID instead of the timeline.
func TestLabelGateOrdersRemovalAgainstStatement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		number int
		posted int
		later  bool
	}{
		{name: "before issue comment in same second", number: 7},
		{name: "before PR pointer in same second", number: 70, posted: 7},
		{name: "after issue comment in same second", number: 7, posted: 7},
		{name: "after PR pointer in same second", number: 70, posted: 70},
		{name: "between statement and pointer", number: 70, posted: 7, later: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testLabelGates(t, func(g *labelGateFixture) {
				g.gh.addLabel(tc.number, actionLabel)
				if tc.posted != 0 {
					g.postTo(tc.posted)
				}
				if tc.later {
					g.gh.now = g.gh.now.Add(time.Second)
				}
				g.gh.removeLabel(tc.number)
				if tc.later {
					g.gh.now = g.gh.now.Add(time.Second)
				}
				g.postTo(70)
				g.pass(false)
				if tc.posted == tc.number || tc.later {
					g.pass(true)
					g.expectTargets("comment:7", "comment:70")
				} else {
					g.pass(false)
					g.expectTargets("comment:7", "comment:70", "label:7", "label:70")
				}
			})
		})
	}
}

// Reject guessing the order of a tied removal while GitHub has yet to list
// the corresponding comment in its timeline.
func TestLabelGateWaitsForTimelineComment(t *testing.T) {
	testLabelGates(t, func(g *labelGateFixture) {
		g.postTo(70)
		g.gh.addLabel(70, actionLabel)
		g.gh.removeLabel(70)
		timeline := g.gh.timeline[70]
		g.gh.timeline[70] = timeline[1:]
		if finished, _, err := g.step(g.t.Context(), g.cause); finished || err == nil {
			g.t.Fatalf("gate finished = %v, error %v, want a retry", finished, err)
		}
		g.gh.timeline[70] = timeline
		g.pass(false)
		g.pass(true)
		g.expectTargets("comment:7", "comment:70")
	})
}

// Reject forgetting a later labelled pull request that was observed while the
// issue still carried its label.
func TestLabelGateRecordsLabelledReplacement(t *testing.T) {
	testLabelGates(t, func(g *labelGateFixture) {
		g.raise()
		g.gh.removeLabel(70)
		g.gh.openPR[7] = 71
		g.gh.addLabel(71, actionLabel)
		g.pass(false)
		delete(g.gh.openPR, 7)
		g.gh.removeLabel(7)
		g.pass(false)
		g.gh.removeLabel(71)
		g.pass(true)
		g.expectTargets("comment:7", "comment:70", "label:7", "label:70")
	})
}

// Reject treating a failed observation as a missing pull request.
func TestLabelGateMissingCoveredPullRequest(t *testing.T) {
	g := setupLabelGate(t, "hold")
	g.raise()
	delete(g.gh.openPR, 7)
	g.gh.removeLabel(7)
	g.gh.labelErrors = map[int]error{70: &ghapi.StatusError{Status: http.StatusServiceUnavailable}}
	if finished, _, err := g.step(t.Context(), g.cause); finished || !errors.Is(err, g.gh.labelErrors[70]) {
		t.Fatalf("gate finished = %v, error %v, want a retry", finished, err)
	}
	g.gh.labelErrors[70] = &ghapi.StatusError{Status: http.StatusNotFound}
	g.pass(true)
}

// Reject dropping the PR number when recording a cycle already held by a
// maintainer's label, before any statement or pointer is needed.
func TestCycleHoldRecordsAlreadyLabelledPullRequest(t *testing.T) {
	f := setup(t)
	f.gh.openPR = map[int]int{7: 70}
	f.gh.addLabel(70, actionLabel)
	cycle := issues.Cycle[int]{Members: []int{7}, Edges: [][2]int{{7, 7}}}
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{
		7: {Waiting: true, Raise: "cycle-0", Cycle: cycle},
	})
	r := decisions.HoldRequest{Number: 7, Category: decisions.HoldDependencyCycle, Cause: "cycle-0", Cycle: &cycle}
	if state := f.holdPass(r); state != decisions.Held {
		t.Fatalf("cycle with a labelled pull request = %s, want held", state)
	}
	delete(f.gh.openPR, 7)
	if state := f.holdPass(r); state != decisions.Held {
		t.Fatalf("cycle with a closed labelled pull request = %s, want held", state)
	}
	f.gh.removeLabel(70)
	if state := f.holdPass(r); state != decisions.Released {
		t.Fatalf("cycle after the label was removed = %s, want released", state)
	}
	f.expectTargets()
}

// A service that only drives mechanical holds must reject questions before
// persisting an unanswered decision that no asker could deliver.
func TestSettleWithoutAskerWritesNothing(t *testing.T) {
	f := setup(t)
	service, err := decisions.New(f.store, f.gh, nil, decisions.Config{Prefix: "seter"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Settle(t.Context(), question(7)); err == nil {
		t.Fatal("settled a question without an asker")
	}
	keys, err := f.store.List(t.Context(), controlplane.Decision)
	if err != nil || len(keys) != 0 {
		t.Fatalf("decisions written = %v, error %v", keys, err)
	}
}
