package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// A deferral that resets spending would let the author run twelve attempts
// after two blockers close. Spending stays in force until a release.
func TestDeferralsGrantAttemptsWithoutResettingSpend(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deferrals    []issue.Attempt
		openBlockers []int
		want         int
	}{
		{"two legacy deferrals", []issue.Attempt{{Blocker: 9}, {Blocker: 10}}, nil, 8},
		{"open legacy blocker", []issue.Attempt{{Blocker: 9}}, []int{9}, 4},
		{"some blockers are still open", []issue.Attempt{{Blockers: []int{9, 10, 11}}}, []int{10}, 4},
		{"all blockers are closed", []issue.Attempt{{Blockers: []int{9, 10, 11}}}, nil, 6},
		{"retry", []issue.Attempt{attemptRow("")}, nil, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = 4
			role := config.RoleImplementer
			o := observed{Snapshot: issue.Snapshot{Plan: inForce}, blockedBy: tc.openBlockers}
			failed := endedRow(role, issue.OutcomeChecksFailed)
			// A model that reports a need spends an attempt. An operator
			// stop below leaves the allowance intact.
			o.Ledger.Attempts = append(o.Ledger.Attempts, stoppedRow(role, issue.Need{Kind: issue.NeedPrerequisite}))
			for range base - 2 {
				o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			}
			for _, a := range tc.deferrals {
				a.Role, a.Outcome = issue.RoleKindling, issue.OutcomeDeferred
				o.Ledger.Attempts = append(o.Ledger.Attempts, a)
			}
			for spent := base - 1; spent < tc.want-1; spent++ {
				o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, operatorStoppedRow(role))
			limits := config.Limits{Attempts: base}
			if act := implement(o, limits, nil, "try again"); act.kind != actImplement {
				t.Fatalf("after %d author attempts, got %s (%s), want another attempt", tc.want-1, act.kind, act.reason)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			if act := implement(o, limits, nil, "try again"); act.kind != actEscalate || act.statement.Cause != issue.CauseBudget {
				t.Errorf("after %d author attempts, got %s (%s), want a budget escalation", tc.want, act.kind, act.reason)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, kindlingRow(issue.OutcomeReleased))
			if got := attemptAllowance(o.Ledger, role, base, nil); got != base || o.Ledger.SpentAttempts(role) != 0 {
				t.Errorf("release kept spent attempts or credits: allowance %d, spent %d", got, o.Ledger.SpentAttempts(role))
			}
		})
	}
}

// Completing an issue resets profile choice, while spending and history still
// belong to the same allowance. A release clears both spending and grants.
func TestCompletionPreservesAttemptsSinceRelease(t *testing.T) {
	const base = 4
	const role = config.RoleImplementer
	for _, legacy := range []bool{false, true} {
		name := "completion row"
		if legacy {
			name = "legacy closed met"
		}
		t.Run(name, func(t *testing.T) {
			l := issue.Ledger{Attempts: []issue.Attempt{
				planned(),
				{Role: issue.RoleKindling, Outcome: issue.OutcomeDeferred, Blocker: 9},
				{Role: issue.RoleKindling, Outcome: issue.OutcomeDeferred, Blocker: 10},
			}}
			for range 7 {
				l.Attempts = append(l.Attempts, endedRow(role, issue.OutcomeChecksFailed, withCost(1)))
			}
			met := issue.Attempt{Role: role, Outcome: issue.OutcomeMet, Met: &issue.MetEvidence{Closed: legacy}, Started: planStarted.Add(time.Minute)}
			l.Attempts = append(l.Attempts, met)
			if !legacy {
				l.Attempts = append(l.Attempts, issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeCompleted, Completion: &issue.Completion{Decision: met.Started}})
			}

			if got := l.SpentAttempts(role); got != 8 {
				t.Errorf("spent attempts = %d, want 8", got)
			}
			if got := attemptAllowance(l, role, base, nil); got != 8 {
				t.Errorf("allowance = %d, want 8", got)
			}
			if got := l.RecordedSpend(); got != 7 {
				t.Errorf("spend = %g, want 7", got)
			}
			if got := len(l.Current()); got != 0 {
				t.Errorf("current entries after completion = %d, want 0", got)
			}

			l.Attempts = append(l.Attempts, kindlingRow(issue.OutcomeReleased))
			if got, spent := attemptAllowance(l, role, base, nil), l.SpentAttempts(role); got != base || spent != 0 {
				t.Errorf("after release, allowance = %d and spent = %d, want %d and 0", got, spent, base)
			}
		})
	}
}

func rewrittenRejectionLedger() issue.Ledger {
	return issue.Ledger{Attempts: []issue.Attempt{
		implemented("h1", 1),
		reviewed(issue.OutcomeChanges),
		doneRow(config.RoleResolver, withFrom("h1"), withHead("h2")),
		doneRow(config.RoleFixer, withFrom("h2"), withHead("h3")),
		reviewRow(config.RoleReviewer, issue.OutcomeChanges, "h3"),
	}}
}

const legacyLedgerDocument = `{"ledger":{"attempts":[{
		"role":"implementer","profile":"one/a/low","session":"s1","outcome":"done",
		"cost":12.5,"started":"2026-12-06T00:00:00Z",
		"session_usage":[{"model":"m","input":90,"output":4,"cache_read":5,"cache_write":6}]
	}]}}`

// A legacy row has a baseline and a charge, but no attempt token or rate
// snapshot. Rewriting it must preserve that distinction.
func TestLegacyLedgerKeepsChargeAndBaseline(t *testing.T) {
	f := newFixture(t)
	f.initStore()
	f.writeRawDocument(7, legacyLedgerDocument)
	f.reopenStore()

	l := f.document().Ledger
	wantBaseline := []agent.Usage{{Model: "m", Input: 90, Output: 4, CacheRead: 5, CacheWrite: 6}}
	if got := l.SessionBaseline("s1"); !slices.Equal(got, wantBaseline) {
		t.Fatalf("baseline = %+v, want %+v", got, wantBaseline)
	}

	body := issue.RenderLedger(l)
	if !strings.Contains(body, "| No recorded rates | $12.50 |") || !strings.Contains(body, "Total recorded spend: $12.50") {
		t.Errorf("rewritten ledger missing legacy charge or rates indication:\n%s", body)
	}
	f.seed(func(doc *issue.Document) { doc.Ledger = l })

	type rawLedger struct {
		Attempts []map[string]json.RawMessage
	}
	var raw struct {
		Ledger rawLedger
	}
	data, _ := f.rawDocument(7)
	if err := json.Unmarshal(data, &raw); err != nil || len(raw.Ledger.Attempts) != 1 {
		t.Fatalf("rewritten ledger = %+v, err = %v", raw, err)
	}
	if _, present := raw.Ledger.Attempts[0]["usage"]; present {
		t.Errorf("legacy row acquired a usage field: %s", raw.Ledger.Attempts[0]["usage"])
	}
	if string(raw.Ledger.Attempts[0]["cost_unverified"]) != "true" {
		t.Errorf("legacy row lost its cost uncertainty: %s", data)
	}
	rewritten := f.document().Ledger
	if !slices.Equal(rewritten.SessionBaseline("s1"), wantBaseline) || rewritten.TotalSpend() != 12.5 {
		t.Errorf("rewritten ledger = %+v", rewritten)
	}
}

// Pricing must subtract only the matching baseline, honor a model's own
// configured rate (even zero), and identify when the profile rate was used.
func TestPriceRecordsModelDeltasAndAppliedRates(t *testing.T) {
	primary := agent.Price{Input: 1e6, CacheRead: 2e6, CacheWrite: 3e6, Output: 4e6}
	secondary := agent.Price{Input: 5e6, CacheRead: 6e6, CacheWrite: 7e6, Output: 8e6}
	cfg := config.Config{Models: map[string]config.Model{
		"one/a": {ID: "primary", Price: primary},
		"one/b": {ID: "secondary", Price: secondary},
		"one/c": {ID: "free"},
	}}
	reported := map[string]agent.Usage{
		"primary":   {Model: "primary", Input: 14, CacheRead: 26, CacheWrite: 38, Output: 50},
		"secondary": {Model: "secondary", Input: 1, CacheRead: 2, CacheWrite: 3, Output: 4},
		"unknown":   {Model: "unknown", Input: 2, CacheRead: 3, CacheWrite: 4, Output: 5},
		"free":      {Model: "free", Input: 9},
	}
	baseline := map[string]agent.Usage{
		"primary": {Model: "primary", Input: 10, CacheRead: 20, CacheWrite: 30, Output: 40},
		"absent":  {Model: "absent", Input: 100},
	}

	usage, cost, other := price(reported, baseline, "primary", cfg.Price, slog.Default())
	want := []issue.ModelUsage{
		{Tokens: agent.Usage{Model: "free", Input: 9}},
		{Tokens: agent.Usage{Model: "primary", Input: 4, CacheRead: 6, CacheWrite: 8, Output: 10}, Price: primary},
		{Tokens: agent.Usage{Model: "secondary", Input: 1, CacheRead: 2, CacheWrite: 3, Output: 4}, Price: secondary},
		{Tokens: agent.Usage{Model: "unknown", Input: 2, CacheRead: 3, CacheWrite: 4, Output: 5}, Price: primary, FallbackModel: "primary"},
	}
	if !slices.Equal(usage, want) || cost != 190 || !slices.Equal(other, []string{"free", "secondary", "unknown"}) {
		t.Fatalf("usage = %+v, cost = %v, other models = %v, want usage %+v, cost 190 and three other models", usage, cost, other, want)
	}
	body := issue.RenderLedger(issue.Ledger{Attempts: []issue.Attempt{{Usage: usage, Cost: cost}}})
	if !strings.Contains(body, "| Tokens (input / cached input / cache write / output) | Cost |") ||
		!strings.Contains(body, "| 16 / 11 / 15 / 19 | $190.00 |") {
		t.Errorf("ledger missing totals in token-kind order:\n%s", body)
	}
}

// Model-written text cannot add a marker of its own to the display.
func TestMarkerSurvivesHostileText(t *testing.T) {
	r := issue.Review{Head: "h", Verdict: issue.OutcomeChanges, Summary: "x --> <!-- kindling:review e30= --> y"}
	marker := issue.KeyMarker(issue.KindReview, "round-1")
	body := (issue.Display{Marker: marker, Body: issue.RenderReview(r)}).Text()
	if markers := markerRE.FindAllString(body, -1); !slices.Equal(markers, []string{marker}) {
		t.Fatalf("display markers = %q, want only %q", markers, marker)
	}
}

// Plans, triage decisions, diagnoses and scout reports already in the store must
// still be found by readers that look for done.
func TestStoredSuccessReadsAsDone(t *testing.T) {
	for role, outcome := range map[string]string{
		config.RolePlanner: "planned", config.RoleTriager: "triaged",
		config.RoleDiagnoser: "diagnosed", config.RoleScout: "scouted",
	} {
		var doc issue.Document
		err := json.Unmarshal(fmt.Appendf(nil, `{"ledger": {"attempts": [{"role": %q, "outcome": %q}]}}`, role, outcome), &doc)
		if err != nil {
			t.Fatal(err)
		}
		if a := doc.Ledger.Last(); a == nil || a.Outcome != issue.OutcomeDone {
			t.Errorf("stored %s outcome %q = %+v, want done", role, outcome, a)
		}
	}
}

// Validating stored severities against the current template could refuse the
// issue document or drop the finding from the rendered review.
func TestStoredStructureFindingRenders(t *testing.T) {
	var doc issue.Document
	err := json.Unmarshal([]byte(`{
		"ledger": {"attempts": [{"role": "scout", "outcome": "scouted", "trigger": "structure"}]},
		"pull_requests": {"70": {"reviews": [{"value": {
			"head": "h1",
			"verdict": "approve",
			"findings": [{"path": "a.go", "line": 3, "severity": "structure", "body": "A second name resolver."}]
		}}]}}
	}`), &doc)
	if err != nil {
		t.Fatal(err)
	}
	if a := doc.Ledger.Last(); a == nil || a.Trigger != "structure" || a.Outcome != issue.OutcomeDone {
		t.Fatalf("stored scout attempt = %+v, want done with the structure trigger", a)
	}
	review := doc.PullRequests[70].LatestReview()
	if review == nil {
		t.Fatal("issue document lost the stored review")
	}
	if got, want := issue.RenderReview(*review), "- **structure** `a.go:3`: A second name resolver."; !strings.Contains(got, want) {
		t.Errorf("rendered review = %q, want it to contain %q", got, want)
	}
}

func TestRounds(t *testing.T) {
	done := json.RawMessage(`{"status":"done","summary":"s","commit_subject":"c","commit_body":"b","need":{}}`)
	type call struct{ brief, resume string }

	// script returns an attempt func that records its calls and a check func
	// that returns the given reports in order ("" means passed).
	script := func(reports ...string) (*[]call, func(*issue.Attempt, agentTurn) (agentRun, error), func() (bool, string, error)) {
		var calls []call
		var cumulative int64 = 10
		session := "existing"
		attempt := func(rec *issue.Attempt, turn agentTurn) (agentRun, error) {
			calls = append(calls, call{turn.text, turn.resume})
			delta := int64(len(calls))
			if turn.resume == "" {
				cumulative = 0
				session = fmt.Sprintf("fresh-%d", len(calls))
			}
			cumulative += delta
			run := agentRun{
				session: session, result: done, cost: float64(delta),
				sessionUsage: []agent.Usage{{Model: "m", Input: cumulative}},
				usage:        []issue.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: delta}, Price: agent.Price{Input: 1e6}}},
			}
			addRun(rec, run)
			return run, nil
		}
		i := 0
		check := func() (bool, string, error) {
			r := reports[i]
			i++
			return r == "", r, nil
		}
		return &calls, attempt, check
	}

	t.Run("fix rounds resume the session with the report", func(t *testing.T) {
		calls, attempt, check := script("fail A", "fail B", "")
		res, err := rounds{max: 3, attempt: attempt, check: check, canResume: func(string) bool { return true }}.run(attemptRow(""), "brief", "existing")
		if err != nil || res.record.Outcome != issue.OutcomeDone || res.record.Rounds != 3 || res.record.Cost != 6 {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
		if res.record.FixRounds == nil || *res.record.FixRounds != 2 {
			t.Fatalf("fix rounds = %v, want two", res.record.FixRounds)
		}
		if !slices.Equal(res.record.Usage, []issue.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: 6}, Price: agent.Price{Input: 1e6}}}) ||
			!slices.Equal(res.record.SessionUsage, []agent.Usage{{Model: "m", Input: 16}}) {
			t.Errorf("resumed rounds ledger row = %+v", res.record)
		}
		if (*calls)[0] != (call{"brief", "existing"}) {
			t.Errorf("first call = %+v", (*calls)[0])
		}
		if c := (*calls)[2]; c.resume != "existing" || !strings.Contains(c.brief, "fail B") {
			t.Errorf("third call = %+v, want a resume with the latest report", c)
		}
	})

	t.Run("the same failure twice stops early", func(t *testing.T) {
		_, attempt, check := script("fail A", "fail A", "")
		res, _ := rounds{max: 5, attempt: attempt, check: check, canResume: func(string) bool { return true }}.run(attemptRow(""), "brief", "")
		if res.record.Outcome != issue.OutcomeNoProgress || res.record.Rounds != 2 {
			t.Errorf("res = %+v", res)
		}
	})

	t.Run("round limit", func(t *testing.T) {
		_, attempt, check := script("fail A", "fail B", "fail C")
		res, _ := rounds{max: 2, attempt: attempt, check: check, canResume: func(string) bool { return true }}.run(attemptRow(""), "brief", "")
		if res.record.Outcome != issue.OutcomeChecksFailed || res.record.Rounds != 2 || res.report != "fail B" {
			t.Errorf("res = %+v", res)
		}
	})

	t.Run("without resume the brief is repeated with the report", func(t *testing.T) {
		calls, attempt, check := script("fail A", "")
		res, err := rounds{max: 3, attempt: attempt, check: check}.run(attemptRow(""), "brief", "")
		if c := (*calls)[1]; c.resume != "" || !strings.HasPrefix(c.brief, "brief") || !strings.Contains(c.brief, "fail A") {
			t.Errorf("second call = %+v", c)
		}
		if err != nil || res.record.Cost != 3 || res.record.Session != "fresh-2" ||
			!slices.Equal(res.record.Usage, []issue.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: 3}, Price: agent.Price{Input: 1e6}}}) ||
			!slices.Equal(res.record.SessionUsage, []agent.Usage{{Model: "m", Input: 2}}) {
			t.Errorf("fresh rounds ledger row = %+v, err = %v", res.record, err)
		}
	})

	t.Run("a prerequisite stops before the checks", func(t *testing.T) {
		attempt := func(*issue.Attempt, agentTurn) (agentRun, error) {
			return agentRun{result: json.RawMessage(`{"status":"stopped","need":{"kind":"prerequisite","summary":"A or B?","what":"A or B?","why":"This attempt cannot provide it."}}`)}, nil
		}
		check := func() (bool, string, error) { return false, "", errors.New("checks ran") }
		res, err := rounds{max: 3, attempt: attempt, check: check}.run(attemptRow(""), "brief", "")
		if err != nil || res.record.Outcome != issue.OutcomeStopped || res.record.Detail != "A or B?" {
			t.Errorf("res = %+v, err = %v", res, err)
		}
	})

	t.Run("a failed run is reported as is", func(t *testing.T) {
		attempt := func(*issue.Attempt, agentTurn) (agentRun, error) {
			return agentRun{outcome: issue.OutcomeTimeout, detail: "runtime limit"}, nil
		}
		res, _ := rounds{max: 3, attempt: attempt}.run(attemptRow(""), "brief", "")
		if !reflect.DeepEqual([]string{res.record.Outcome, res.record.Detail}, []string{issue.OutcomeTimeout, "runtime limit"}) {
			t.Errorf("res = %+v", res)
		}
	})
}

// A model reads issues and comments with kindling's markers removed. Rejects a
// render that passes a marker through, strips text around it, or strips an
// outsider's text instead of withholding it.
func TestRenderStripsMarkersAfterAdmission(t *testing.T) {
	marker, err := encodeMarker("origin", map[string]int{"for": 34})
	if err != nil {
		t.Fatal(err)
	}
	s := &Kindling{authors: []string{"maintainer"}}

	got, ok := s.render("maintainer", "Done when it works.\n\n"+marker+"\n"+issue.KeyMarker(issue.KindPlan, "an-attempt")+"\n")
	if !ok || got != "Done when it works." {
		t.Errorf("render(maintainer) = %q, %t", got, ok)
	}
	if got, ok := s.render("outsider", "text "+marker); ok {
		t.Errorf("render(outsider) = %q, admitted", got)
	}
}

func environmentNeed() issue.Need {
	return issue.Need{
		Kind: issue.NeedEnvironment, Summary: "Two commands are missing",
		What: "Added them to the shell declaration.", Why: "The turn needs the shell reloaded.",
		Tools: []string{"bash", "kindling-test-tool"},
	}
}

// Reloads must precede all validation and checks and use the same session
// without spending rounds.
func TestEnvironmentStopReloadsBeforeChecking(t *testing.T) {
	const report = "bash: provided\nkindling-test-tool: not on PATH"
	for _, exhaust := range []bool{false, true} {
		name := "continues to check"
		if exhaust {
			name = "exhausts reloads"
		}
		t.Run(name, func(t *testing.T) {
			var turns, reloads, checks, validations int
			need := environmentNeed()
			r := rounds{
				max: 1, role: config.RoleImplementer, reloads: 2, canResume: func(string) bool { return true },
				attempt: func(_ *issue.Attempt, turn agentTurn) (agentRun, error) {
					turns++
					if turns > 1 && (turn.resume != "s1" || !strings.Contains(turn.text, report)) {
						t.Fatalf("turn %d did not resume with the reload report: %+v", turns, turn)
					}
					if turns > 3 {
						t.Fatal("continued after using both reloads")
					}
					result := implementerResult{Status: issue.OutcomeStopped, Need: need}
					if turns == 2 && !exhaust {
						result = implementerResult{Status: issue.OutcomeDone}
					}
					return agentRun{session: "s1", result: json.RawMessage(mustJSON(result))}, nil
				},
				reload: func(tools []string) (string, error) {
					reloads++
					if !slices.Equal(tools, need.Tools) || turns != reloads {
						t.Fatalf("reload %d at turn %d for %v", reloads, turns, tools)
					}
					return report, nil
				},
				validate: func(implementerResult, json.RawMessage) (string, error) {
					validations++
					if exhaust || turns != 2 {
						t.Fatal("validated drafts after an environment stop")
					}
					return "", nil
				},
				check: func() (bool, string, error) {
					checks++
					if exhaust || turns != 2 {
						t.Fatal("checked after an environment stop")
					}
					return true, "", nil
				},
			}
			res, err := r.run(attemptRow(""), "brief", "")
			if err != nil || res.record.Rounds != 1 {
				t.Fatalf("attempt = %+v, err = %v", res.record, err)
			}
			if exhaust {
				n := res.record.Need
				if reloads != 2 || checks != 0 || validations != 0 || turns != 3 ||
					res.record.Outcome != issue.OutcomeStopped || n == nil || n.Kind != issue.NeedPrerequisite ||
					!strings.Contains(n.What, "bash, kindling-test-tool") || !strings.Contains(n.What, report) {
					t.Errorf("exhaustion result = %+v, need = %+v, turns = %d, reloads = %d", res.record, n, turns, reloads)
				}
			} else if res.record.Outcome != issue.OutcomeDone || checks != 1 || validations != 1 || reloads != 1 {
				t.Errorf("attempt = %+v, checks = %d, validations = %d, reloads = %d", res.record, checks, validations, reloads)
			}
		})
	}
}

// The model gets one chance to correct a need, with the refusal and context.
func TestInvalidNeedGetsOneRepair(t *testing.T) {
	turns := 0
	r := rounds{
		max: 1, role: config.RoleImplementer, canResume: func(string) bool { return true },
		attempt: func(_ *issue.Attempt, turn agentTurn) (agentRun, error) {
			turns++
			if turns > 2 {
				t.Fatal("a second invalid need got another repair")
			}
			if turns == 2 && (turn.resume != "s1" || !strings.Contains(turn.text, "at least one tool")) {
				t.Fatalf("repair turn = %+v", turn)
			}
			n := environmentNeed()
			n.Tools = nil
			return agentRun{session: "s1", result: json.RawMessage(mustJSON(implementerResult{Status: issue.OutcomeStopped, Need: n}))}, nil
		},
	}
	res, err := r.run(attemptRow(""), "brief", "")
	if err != nil || turns != 2 || res.record.Rounds != 1 || res.record.Outcome != issue.OutcomeFailed ||
		!strings.Contains(res.record.Detail, "need refused") {
		t.Errorf("attempt = %+v, err = %v, turns = %d", res.record, err, turns)
	}
}

// A handover explains the failing check without changing the attempt outcome.
// With no session, kindling still supplies the report to the next author.
func TestChecksFailedCarriesHandover(t *testing.T) {
	for _, session := range []string{"s1", ""} {
		t.Run("session="+session, func(t *testing.T) {
			n := issue.Need{Kind: issue.NeedHandover, Summary: "checks failed", What: "Tried a fix", Why: "The failure remained", State: "check fails", Suggest: "retry"}
			calls := 0
			r := rounds{
				max: 1, canResume: func(string) bool { return true },
				attempt: func(rec *issue.Attempt, _ agentTurn) (agentRun, error) {
					rec.Session = session
					return agentRun{session: session, result: json.RawMessage(mustJSON(implementerResult{Status: issue.OutcomeDone}))}, nil
				},
				check: func() (bool, string, error) { return false, "last failure", nil },
				handover: func(a *issue.Attempt) (issue.Need, bool, error) {
					calls++
					if session == "" || a.Session != session {
						t.Fatalf("handover resumed %q, want %q", a.Session, session)
					}
					return n, true, nil
				},
			}
			res, err := r.run(attemptRow(""), "brief", "")
			if err != nil || res.record.Outcome != issue.OutcomeChecksFailed || res.record.Need == nil {
				t.Fatalf("attempt = %+v, err = %v", res.record, err)
			}
			got := res.record.Need
			if session == "" {
				if calls != 0 || !got.Built || got.Kind != issue.NeedHandover || got.State != "last failure" || got.Suggest != "retry" {
					t.Errorf("built handover = %+v, turns = %d", got, calls)
				}
			} else if calls != 1 || !reflect.DeepEqual(*got, n) {
				t.Errorf("agent handover = %+v, turns = %d", got, calls)
			}
		})
	}
}

func TestNeedValidation(t *testing.T) {
	tests := []struct {
		name, role string
		change     func(*issue.Need)
	}{
		{"empty summary", config.RoleImplementer, func(n *issue.Need) { n.Summary = "" }},
		{"long summary", config.RoleImplementer, func(n *issue.Need) { n.Summary = strings.Repeat("é", 121) }},
		{"multiline summary", config.RoleImplementer, func(n *issue.Need) { n.Summary = "one\ntwo" }},
		{"empty what", config.RoleImplementer, func(n *issue.Need) { n.What = "" }},
		{"long what", config.RoleImplementer, func(n *issue.Need) { n.What = strings.Repeat("w", 4001) }},
		{"empty why", config.RoleImplementer, func(n *issue.Need) { n.Why = "" }},
		{"long why", config.RoleImplementer, func(n *issue.Need) { n.Why = strings.Repeat("w", 4001) }},
		{"no tools", config.RoleImplementer, func(n *issue.Need) { n.Tools = nil }},
		{"option as tool", config.RoleImplementer, func(n *issue.Need) { n.Tools = []string{"-rf"} }},
		{"spaces in tool", config.RoleImplementer, func(n *issue.Need) { n.Tools = []string{"a b"} }},
		{"resolver environment", config.RoleResolver, func(*issue.Need) {}},
		{"planner handover", config.RolePlanner, func(n *issue.Need) { n.Kind, n.State, n.Suggest = issue.NeedHandover, "test fails", "retry" }},
		{"handover without state", config.RoleImplementer, func(n *issue.Need) { n.Kind, n.Suggest = issue.NeedHandover, "retry" }},
		{"handover without suggestion", config.RoleDesigner, func(n *issue.Need) { n.Kind, n.State = issue.NeedHandover, "test fails" }},
		{"unknown category", config.RoleFixer, func(n *issue.Need) { n.Kind, n.Category, n.Do = issue.NeedMaintainer, "other", "act" }},
		{"empty maintainer steps", config.RoleFixer, func(n *issue.Need) { n.Kind, n.Category = issue.NeedMaintainer, "access" }},
		{"unknown kind", config.RoleImplementer, func(n *issue.Need) { n.Kind = "other" }},
	}
	valid := environmentNeed()
	valid.Summary = strings.Repeat("é", 120)
	if problems := validateNeed(config.RoleImplementer, valid); len(problems) != 0 {
		t.Fatalf("valid environment need refused: %v", problems)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := environmentNeed()
			tc.change(&n)
			if problems := validateNeed(tc.role, n); len(problems) == 0 {
				t.Errorf("accepted an invalid need: %+v", n)
			}
		})
	}
}

func TestValidatePlannerSplitNeed(t *testing.T) {
	valid := plannerSplitNeed()
	if problems := validateNeed(config.RolePlanner, valid); len(problems) != 0 {
		t.Fatalf("valid planner split refused: %v", problems)
	}
	for _, tc := range []struct {
		name, role string
		change     func(*issue.Need)
	}{
		{"missing first part", config.RolePlanner, func(n *issue.Need) { n.What = "" }},
		{"missing remainder", config.RolePlanner, func(n *issue.Need) { n.State = "" }},
		{"implementer split", config.RoleImplementer, func(*issue.Need) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := valid
			tc.change(&n)
			if problems := validateNeed(tc.role, n); len(problems) == 0 {
				t.Errorf("accepted an invalid split from %s: %+v", tc.role, n)
			}
		})
	}
}
