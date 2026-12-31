package ask_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/ask"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

const (
	mainHead  = "default-head"
	profile   = "fake/model/default"
	oneAnswer = `{"answers":[{"item":"1","answer":"continue","reason":"The checks passed."}]}`
	batchID   = "batch/7/classify/a#1"
)

type fixture struct {
	t        *testing.T
	path     string
	now      time.Time
	store    *controlplane.Store
	decision *decisions.Decisions
	leases   *controlplane.Leases
	asker    *ask.Asker
	github   *holdtest.GitHub
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, path: filepath.Join(t.TempDir(), "seter.db"), now: time.Now(), github: holdtest.NewGitHub()}
	if _, err := controlplane.Init(t.Context(), f.path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	f.open()
	t.Cleanup(func() { _ = f.store.Close() })
	return f
}

func (f *fixture) open() {
	f.t.Helper()
	ctx := f.t.Context()
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	store, err := controlplane.Open(ctx, f.path, "o/r")
	if err != nil {
		f.t.Fatal(err)
	}
	f.store = store
	if err := store.RecordTarget([]byte(`[commands]
check = ["check"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
`), mainHead); err != nil {
		f.t.Fatal(err)
	}
	p, err := agent.ParseProfile(profile)
	if err != nil {
		f.t.Fatal(err)
	}
	pacing, err := budget.New(store, &agent.Config{
		Roles:  map[string][]agent.Profile{roles.DecisionRole: {p}},
		Models: map[string]string{"fake/model": "model-id"},
		Prices: map[string]agent.Price{"model-id": {Input: 2}},
	}, nil, budget.Config{})
	if err != nil {
		f.t.Fatal(err)
	}
	clock := func() time.Time { return f.now }
	f.leases = controlplane.NewLeases(store, controlplane.LeaseConfig{Now: clock, Admit: pacing.Admits})
	f.asker = ask.New(store, f.leases, pacing)
	f.decision, err = decisions.New(store, f.github, f.asker, decisions.Config{Prefix: "seter", Now: clock, MaxBatch: 3})
	if err != nil {
		f.t.Fatal(err)
	}
}

func question(target int, cause string) decisions.Question {
	return decisions.Question{
		Target:   target,
		Rule:     "classify",
		Cause:    cause,
		Kind:     "classification",
		Context:  "Shared evidence",
		Text:     "What should happen to " + cause + "?",
		Options:  []string{"stop", "continue"},
		Default:  "stop",
		Deadline: time.Hour,
		Links:    []int{12},
	}
}

func (f *fixture) step(q decisions.Question) decisions.Outcome {
	f.t.Helper()
	outcome, _, err := f.decision.Settle(f.t.Context(), q)
	if err != nil {
		f.t.Fatal(err)
	}
	return outcome
}

func (f *fixture) reach(q decisions.Question, key controlplane.Key, phase string) {
	f.t.Helper()
	for range 16 {
		f.step(q)
		row, err := f.store.Get(f.t.Context(), key)
		if err != nil {
			f.t.Fatal(err)
		}
		if row.Phase == phase {
			return
		}
	}
	f.t.Fatalf("%s did not reach %s", key.ID, phase)
}

func (f *fixture) advance(qs ...decisions.Question) {
	f.t.Helper()
	for range 12 {
		for _, q := range qs {
			f.step(q)
		}
	}
}

func (f *fixture) sync(report controlplane.SyncReport) controlplane.SyncAnswer {
	f.t.Helper()
	report.Labels = []string{"fake"}
	answer, err := f.leases.Sync(f.t.Context(), "runner", report)
	if err != nil {
		f.t.Fatal(err)
	}
	return answer
}

func (f *fixture) grant() controlplane.LeaseGrant {
	f.t.Helper()
	answer := f.sync(controlplane.SyncReport{FreeSlots: map[string]int{"agent": 1}})
	if len(answer.Granted) != 1 {
		f.t.Fatalf("grants = %+v, want one", answer.Granted)
	}
	return answer.Granted[0]
}

func (f *fixture) noGrant() {
	f.t.Helper()
	if answer := f.sync(controlplane.SyncReport{FreeSlots: map[string]int{"agent": 1}}); len(answer.Granted) != 0 {
		f.t.Fatalf("unexpected grants: %+v", answer.Granted)
	}
}

func (f *fixture) report(grant controlplane.LeaseGrant, result controlplane.AttemptResult) {
	f.t.Helper()
	if err := f.leases.RecordResult(f.t.Context(), "runner", grant.ID, grant.Generation, result); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) attempts() []controlplane.AttemptRecord {
	f.t.Helper()
	attempts, err := f.store.Attempts(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return attempts
}

var errInterrupted = errors.New("interrupted after send")

type interruptedSend struct {
	decisions.Asker
	afterSend func()
}

func (a interruptedSend) Send(ctx context.Context, batch decisions.Batch) error {
	if err := a.Asker.Send(ctx, batch); err != nil {
		return err
	}
	a.afterSend()
	return errInterrupted
}

// Reject per-question leases, lost dispatch across restart and a duplicate
// grant when the first lease was committed before the dispatch checkpoint.
func TestBatchAskSurvivesRestart(t *testing.T) {
	for _, restart := range []string{"none", "after seal", "before dispatch checkpoint", "while queued"} {
		t.Run(restart, func(t *testing.T) {
			f := setup(t)
			qs := []decisions.Question{question(7, "a"), question(8, "b"), question(7, "c")}
			qs[1].Escalation = decisions.EscalationDirection
			for _, q := range qs {
				key := controlplane.Key{Kind: controlplane.Decision, ID: fmt.Sprintf("%d/classify/%s", q.Target, q.Cause)}
				f.reach(q, key, "waiting")
				f.now = f.now.Add(time.Millisecond)
			}
			batch := controlplane.Key{Kind: controlplane.Decision, ID: batchID}
			f.reach(qs[0], batch, "sealed")
			var grant controlplane.LeaseGrant
			switch restart {
			case "after seal":
				f.open()
			case "before dispatch checkpoint":
				f.step(qs[0]) // Associate the member with the sealed batch.
				f.decision.SetAsker(interruptedSend{Asker: f.asker, afterSend: func() { grant = f.grant() }})
				if _, _, err := f.decision.Settle(t.Context(), qs[0]); !errors.Is(err, errInterrupted) {
					t.Fatalf("interrupted send error = %v", err)
				}
				f.open()
			case "while queued":
				f.reach(qs[0], batch, "dispatched")
				f.open()
			}
			f.advance(qs...)
			if grant.ID == "" {
				grant = f.grant()
			}
			f.noGrant()
			if grant.Role != roles.DecisionRole || grant.StartHead != mainHead || grant.Profile != profile ||
				!strings.HasPrefix(grant.WorkItem, "ask-") || strings.ContainsAny(grant.WorkItem, "/#") {
				t.Fatalf("unexpected Decision lease: %+v", grant)
			}
			for _, part := range []string{
				"## Question 1",
				"## Question 2",
				"## Question 3",
				"What should happen to b?",
				"Target: #8",
				"Rule: `classify`",
				"- `continue`",
				"Default: `stop`",
				"Maintainer allowed: true",
				"Maintainer allowed: false",
				"Links: #12",
			} {
				if !strings.Contains(grant.Brief, part) {
					t.Errorf("brief missing %q:\n%s", part, grant.Brief)
				}
			}
			if strings.Count(grant.Brief, "Shared evidence") != 1 {
				t.Errorf("shared context repeated or missing:\n%s", grant.Brief)
			}
			f.report(grant, controlplane.AttemptResult{
				Outcome: measures.OutcomeDone,
				Body: []byte(
					`{"answers":[{"item":"3","answer":"stop","reason":"Third."},{"item":"1","answer":"continue","reason":"First."},{"item":"2","answer":"continue","reason":"Second."}]}`,
				),
			})
			f.advance(qs...)
			views, err := decisions.ListDecisions(t.Context(), f.store)
			if err != nil || len(views) != len(qs) {
				t.Fatalf("decisions = %+v (%v)", views, err)
			}
			for _, view := range views {
				choice, reason := "continue", "First."
				switch {
				case view.Target == 8:
					reason = "Second."
				case strings.HasSuffix(view.ID, "/c"):
					choice, reason = "stop", "Third."
				}
				if view.Phase != "answered" || view.Answer != choice || view.Reason != reason {
					t.Errorf("decision = %+v, want answer %q with reason %q", view, choice, reason)
				}
			}
			f.noGrant()
			attempts := f.attempts()
			if len(attempts) != 1 || !slices.Equal(attempts[0].Charged, []int{7, 8}) ||
				attempts[0].Rates["model-id"].Input != 2 || attempts[0].Settlement != measures.SettlementApplied {
				t.Fatalf("attempts = %+v, want one applied, priced attempt charged to issues 7 and 8", attempts)
			}
		})
	}
}

// Reject using an unusable result, rescheduling stale demand, or accepting a
// done report that arrives after the lease has expired.
func TestUnusableAskDefaults(t *testing.T) {
	for _, mode := range []string{"failure", "unoffered option", "expired"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			q := question(7, "a")
			q.Urgent = true
			f.advance(q)
			grant := f.grant()
			switch mode {
			case "failure":
				f.report(grant, controlplane.AttemptResult{Outcome: measures.OutcomeFailed})
			case "unoffered option":
				f.report(grant, controlplane.AttemptResult{
					Outcome: measures.OutcomeDone,
					Body: []byte(
						`{"answers":[{"item":"1","answer":"something else","reason":"Outside the options."}]}`,
					),
				})
			case "expired":
				// Simulate Want arriving after the grant raced the Asker's
				// attempt lookup. The stale generation must never run.
				if err := f.leases.Want(controlplane.Job{
					Owner:      controlplane.Decision,
					Generation: grant.Generation,
					Grant:      controlplane.Grant{WorkItem: grant.WorkItem, Role: grant.Role, Profile: grant.Profile},
				}); err != nil {
					t.Fatal(err)
				}
				if changed, err := f.store.ExpireAttempt(t.Context(), grant.ID); err != nil || !changed {
					t.Fatalf("expire = %t, %v", changed, err)
				}
				f.noGrant()
				f.report(grant, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Body: []byte(oneAnswer)})
				if attempts := f.attempts(); len(attempts) != 1 || attempts[0].Settlement != measures.SettlementFenced {
					t.Fatalf("late result was not fenced: %+v", attempts)
				}
			}
			f.advance(q)
			if got := f.step(q); got != (decisions.Outcome{State: decisions.Defaulted, Choice: "stop"}) {
				t.Fatalf("decision = %+v, want default", got)
			}
			f.noGrant()
		})
	}
}

// Reject granting a queued ask at its final deadline and leaving an attempt
// held by the runner when its questions have already defaulted.
func TestAskDeadlines(t *testing.T) {
	for _, running := range []bool{false, true} {
		name := "queued"
		if running {
			name = "running"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			qs := []decisions.Question{question(7, "a"), question(8, "b"), question(7, "c")}
			qs[0].Deadline, qs[1].Deadline, qs[2].Deadline = time.Minute, 2*time.Minute, 2*time.Minute
			f.advance(qs...)
			batch, err := f.store.Get(t.Context(), controlplane.Key{Kind: controlplane.Decision, ID: batchID})
			if err != nil || batch.Phase != "dispatched" {
				t.Fatalf("batch phase = %q, %v, want dispatched", batch.Phase, err)
			}
			f.now = f.now.Add(time.Minute)
			var grant controlplane.LeaseGrant
			if running {
				grant = f.grant() // First deadline passed, sealed members remain.
			}
			f.now = f.now.Add(time.Minute)
			f.noGrant() // Demand is dropped even before Settle observes the deadline.
			f.advance(qs...)
			for _, q := range qs {
				if got := f.step(q); got != (decisions.Outcome{State: decisions.Defaulted, Choice: "stop"}) {
					t.Fatalf("decision = %+v, want deadline default", got)
				}
			}
			if !running {
				if got := f.attempts(); len(got) != 0 {
					t.Fatalf("found attempts after deadline: %+v", got)
				}
				return
			}
			f.report(grant, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Body: []byte(oneAnswer)})
			answer := f.sync(controlplane.SyncReport{
				WorkItems: []string{grant.WorkItem},
				Attempts:  []controlplane.AttemptReport{{ID: grant.ID, Generation: grant.Generation}},
			})
			if !slices.Equal(answer.Acknowledged, []string{grant.ID}) || !slices.Equal(answer.Released, []string{grant.WorkItem}) {
				t.Fatalf("finished ask was not acknowledged and released: %+v", answer)
			}
		})
	}
}

// Reject using the charged issue as the ask's WorkItem or serializing an
// ask with that issue's own lease.
func TestAskDoesNotOwnChargedIssue(t *testing.T) {
	f := setup(t)
	q := question(7, "a")
	q.Urgent = true
	f.advance(q)
	grant := f.grant()
	if attempts, err := f.store.WorkItemAttempts(t.Context(), "7"); err != nil || len(attempts) != 0 {
		t.Fatalf("attempts for issue 7 = %+v, %v", attempts, err)
	}
	if err := f.leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: "7", Role: "implementer"}}); err != nil {
		t.Fatal(err)
	}
	if own := f.grant(); own.WorkItem != "7" || own.ID == grant.ID {
		t.Fatalf("issue did not get its own lease: %+v", own)
	}
}

// Reject defaulting after preparation failed before the Decision role ran.
func TestAskRetriesEnvironmentError(t *testing.T) {
	f := setup(t)
	q := question(7, "a")
	q.Urgent = true
	f.advance(q)
	first := f.grant()
	f.report(first, controlplane.AttemptResult{Outcome: measures.OutcomeFailed, EnvironmentError: "cannot realise shell"})
	f.advance(q)
	second := f.grant()
	if second.WorkItem != first.WorkItem || second.Generation != first.Generation+1 {
		t.Fatalf("retry = %+v, want next generation of %s", second, first.WorkItem)
	}
	f.report(second, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Body: []byte(oneAnswer)})
	f.advance(q)
	if got := f.step(q); got != (decisions.Outcome{State: decisions.Answered, Choice: "continue"}) {
		t.Fatalf("decision = %+v, want answer from retry", got)
	}
	f.noGrant()
}
