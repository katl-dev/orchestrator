package author_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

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
	}.Run(ledger.Attempt{}, "brief", "")
	if err != nil || calls != 1 || res.Record.Outcome != ledger.OutcomeChecksFailed || !strings.Contains(res.Record.Detail, "fixer") {
		t.Errorf("calls %d, outcome %q (%s), err %v; want one call ending checks_failed", calls, res.Record.Outcome, res.Record.Detail, err)
	}
}

func TestRounds(t *testing.T) {
	done := json.RawMessage(`{"status":"done","summary":"s","commit_subject":"c","commit_body":"b","need":{}}`)
	type call struct{ brief, resume string }

	// script returns an attempt func that records its calls and a check func
	// that returns the given reports in order ("" means passed).
	script := func(reports ...string) (*[]call, func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error), func() (bool, string, error)) {
		var calls []call
		var cumulative int64 = 10
		session := "existing"
		turnOf := func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
			calls = append(calls, call{turn.Text, turn.Session})
			delta := int64(len(calls))
			if turn.Session == "" {
				cumulative = 0
				session = fmt.Sprintf("fresh-%d", len(calls))
			}
			cumulative += delta
			observed := attempt.Result{
				Session:      session,
				Result:       done,
				Cost:         float64(delta),
				SessionUsage: []agent.Usage{{Model: "m", Input: cumulative}},
				Usage:        []ledger.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: delta}, Price: agent.Price{Input: 1e6}}},
			}
			attempt.AddRun(rec, observed)
			return jobs.Reply{Session: session, Result: done}, nil
		}
		i := 0
		check := func() (bool, string, error) {
			r := reports[i]
			i++
			return r == "", r, nil
		}
		return &calls, turnOf, check
	}

	t.Run("fix rounds resume the session with the report", func(t *testing.T) {
		calls, attempt, check := script("fail A", "fail B", "")
		res, err := author.Rounds{Max: 3, Attempt: attempt, Check: check, CanResume: func(string) bool { return true }}.Run(ledger.Attempt{}, "brief", "existing")
		if err != nil || res.Record.Outcome != ledger.OutcomeDone || res.Record.Rounds != 3 || res.Record.Cost != 6 {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
		if res.Record.FixRounds == nil || *res.Record.FixRounds != 2 {
			t.Fatalf("fix rounds = %v, want two", res.Record.FixRounds)
		}
		if !slices.Equal(res.Record.Usage, []ledger.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: 6}, Price: agent.Price{Input: 1e6}}}) ||
			!slices.Equal(res.Record.SessionUsage, []agent.Usage{{Model: "m", Input: 16}}) {
			t.Errorf("resumed rounds ledger row = %+v", res.Record)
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
		res, _ := author.Rounds{Max: 5, Attempt: attempt, Check: check, CanResume: func(string) bool { return true }}.Run(ledger.Attempt{}, "brief", "")
		if res.Record.Outcome != ledger.OutcomeNoProgress || res.Record.Rounds != 2 {
			t.Errorf("res = %+v", res)
		}
	})

	t.Run("round limit", func(t *testing.T) {
		_, attempt, check := script("fail A", "fail B", "fail C")
		res, _ := author.Rounds{Max: 2, Attempt: attempt, Check: check, CanResume: func(string) bool { return true }}.Run(ledger.Attempt{}, "brief", "")
		if res.Record.Outcome != ledger.OutcomeChecksFailed || res.Record.Rounds != 2 || res.Report != "fail B" {
			t.Errorf("res = %+v", res)
		}
	})

	t.Run("without resume the brief is repeated with the report", func(t *testing.T) {
		calls, attempt, check := script("fail A", "")
		res, err := author.Rounds{Max: 3, Attempt: attempt, Check: check}.Run(ledger.Attempt{}, "brief", "")
		if c := (*calls)[1]; c.resume != "" || !strings.HasPrefix(c.brief, "brief") || !strings.Contains(c.brief, "fail A") {
			t.Errorf("second call = %+v", c)
		}
		if err != nil || res.Record.Cost != 3 || res.Record.Session != "fresh-2" ||
			!slices.Equal(res.Record.Usage, []ledger.ModelUsage{{Tokens: agent.Usage{Model: "m", Input: 3}, Price: agent.Price{Input: 1e6}}}) ||
			!slices.Equal(res.Record.SessionUsage, []agent.Usage{{Model: "m", Input: 2}}) {
			t.Errorf("fresh rounds ledger row = %+v, err = %v", res.Record, err)
		}
	})

	t.Run("a prerequisite stops before the checks", func(t *testing.T) {
		attempt := func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
			return jobs.Reply{Result: json.RawMessage(`{"status":"stopped","need":{"kind":"prerequisite","summary":"A or B?","what":"A or B?","why":"This attempt cannot provide it."}}`)}, nil
		}
		check := func() (bool, string, error) { return false, "", errors.New("checks ran") }
		res, err := author.Rounds{Max: 3, Attempt: attempt, Check: check}.Run(ledger.Attempt{}, "brief", "")
		if err != nil || res.Record.Outcome != ledger.OutcomeStopped || res.Record.Detail != "A or B?" {
			t.Errorf("res = %+v, err = %v", res, err)
		}
	})

	t.Run("a failed run is reported as is", func(t *testing.T) {
		attempt := func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
			return jobs.Reply{Outcome: ledger.OutcomeTimeout, Detail: "runtime limit"}, nil
		}
		res, _ := author.Rounds{Max: 3, Attempt: attempt}.Run(ledger.Attempt{}, "brief", "")
		if !reflect.DeepEqual([]string{res.Record.Outcome, res.Record.Detail}, []string{ledger.OutcomeTimeout, "runtime limit"}) {
			t.Errorf("res = %+v", res)
		}
	})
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
	}.Run(ledger.Attempt{}, task, "")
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
			r := author.Rounds{
				Max:       1,
				Role:      config.RoleImplementer,
				Reloads:   2,
				CanResume: func(string) bool { return true },
				Attempt: func(_ *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
					turns++
					if turns > 1 && (turn.Session != "s1" || !strings.Contains(turn.Text, report)) {
						t.Fatalf("turn %d did not resume with the reload report: %+v", turns, turn)
					}
					if turns > 3 {
						t.Fatal("continued after using both reloads")
					}
					result := author.ImplementerResult{Status: ledger.OutcomeStopped, Need: need}
					if turns == 2 && !exhaust {
						result = author.ImplementerResult{Status: ledger.OutcomeDone}
					}
					return jobs.Reply{Session: "s1", Result: json.RawMessage(mustJSON(result))}, nil
				},
				Reload: func(tools []string) (string, error) {
					reloads++
					if !slices.Equal(tools, need.Tools) || turns != reloads {
						t.Fatalf("reload %d at turn %d for %v", reloads, turns, tools)
					}
					return report, nil
				},
				Validate: func(author.ImplementerResult, json.RawMessage) (string, error) {
					validations++
					if exhaust || turns != 2 {
						t.Fatal("validated drafts after an environment stop")
					}
					return "", nil
				},
				Check: func() (bool, string, error) {
					checks++
					if exhaust || turns != 2 {
						t.Fatal("checked after an environment stop")
					}
					return true, "", nil
				},
			}
			res, err := r.Run(ledger.Attempt{}, "brief", "")
			if err != nil || res.Record.Rounds != 1 {
				t.Fatalf("attempt = %+v, err = %v", res.Record, err)
			}
			if exhaust {
				n := res.Record.Need
				if reloads != 2 || checks != 0 || validations != 0 || turns != 3 ||
					res.Record.Outcome != ledger.OutcomeStopped || n == nil || n.Kind != ledger.NeedPrerequisite ||
					!strings.Contains(n.What, "bash, kindling-test-tool") || !strings.Contains(n.What, report) {
					t.Errorf("exhaustion result = %+v, need = %+v, turns = %d, reloads = %d", res.Record, n, turns, reloads)
				}
			} else if res.Record.Outcome != ledger.OutcomeDone || checks != 1 || validations != 1 || reloads != 1 {
				t.Errorf("attempt = %+v, checks = %d, validations = %d, reloads = %d", res.Record, checks, validations, reloads)
			}
		})
	}
}

// The model gets one chance to correct a need, with the refusal and context.
func TestInvalidNeedGetsOneRepair(t *testing.T) {
	turns := 0
	r := author.Rounds{
		Max:       1,
		Role:      config.RoleImplementer,
		CanResume: func(string) bool { return true },
		Attempt: func(_ *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
			turns++
			if turns > 2 {
				t.Fatal("a second invalid need got another repair")
			}
			if turns == 2 && (turn.Session != "s1" || !strings.Contains(turn.Text, "at least one tool")) {
				t.Fatalf("repair turn = %+v", turn)
			}
			n := environmentNeed()
			n.Tools = nil
			return jobs.Reply{Session: "s1", Result: json.RawMessage(mustJSON(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: n}))}, nil
		},
	}
	res, err := r.Run(ledger.Attempt{}, "brief", "")
	if err != nil || turns != 2 || res.Record.Rounds != 1 || res.Record.Outcome != ledger.OutcomeFailed ||
		!strings.Contains(res.Record.Detail, "need refused") {
		t.Errorf("attempt = %+v, err = %v, turns = %d", res.Record, err, turns)
	}
}

// A handover explains the failing check without changing the attempt outcome.
// With no session, kindling still supplies the report to the next author.
func TestChecksFailedCarriesHandover(t *testing.T) {
	for _, session := range []string{"s1", ""} {
		t.Run("session="+session, func(t *testing.T) {
			n := ledger.Need{Kind: ledger.NeedHandover, Summary: "checks failed", What: "Tried a fix", Why: "The failure remained", State: "check fails", Suggest: "retry"}
			calls := 0
			r := author.Rounds{
				Max:       1,
				CanResume: func(string) bool { return true },
				Attempt: func(rec *ledger.Attempt, _ jobs.Turn) (jobs.Reply, error) {
					rec.Session = session
					return jobs.Reply{Session: session, Result: json.RawMessage(mustJSON(author.ImplementerResult{Status: ledger.OutcomeDone}))}, nil
				},
				Check: func() (bool, string, error) { return false, "last failure", nil },
				Handover: func(a *ledger.Attempt) (ledger.Need, bool, error) {
					calls++
					if session == "" || a.Session != session {
						t.Fatalf("handover resumed %q, want %q", a.Session, session)
					}
					return n, true, nil
				},
			}
			res, err := r.Run(ledger.Attempt{}, "brief", "")
			if err != nil || res.Record.Outcome != ledger.OutcomeChecksFailed || res.Record.Need == nil {
				t.Fatalf("attempt = %+v, err = %v", res.Record, err)
			}
			got := res.Record.Need
			if session == "" {
				if calls != 0 || !got.Built || got.Kind != ledger.NeedHandover || got.State != "last failure" || got.Suggest != "retry" {
					t.Errorf("built handover = %+v, turns = %d", got, calls)
				}
			} else if calls != 1 || !reflect.DeepEqual(*got, n) {
				t.Errorf("agent handover = %+v, turns = %d", got, calls)
			}
		})
	}
}

// Reject deciding whether to resume a session using the newly chosen profile.
func TestRoundsUseAdoptedProfileForResume(t *testing.T) {
	const original, chosen = "two/c/low", "one/a/low"
	var turns int
	r := author.Rounds{
		Max:       2,
		CanResume: func(profile string) bool { return profile == chosen },
		Attempt: func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
			turns++
			if turns == 1 {
				rec.Profile = original // adopt the suspended attempt
			} else if rec.Profile != original || turn.Session != "" || !strings.HasPrefix(turn.Text, "brief") || !strings.Contains(turn.Text, "failed check") {
				t.Fatalf("next turn did not use the adopted profile with a fresh brief: %+v, profile %s", turn, rec.Profile)
			}
			return jobs.Reply{Session: "s1", Result: []byte(`{"status":"done"}`)}, nil
		},
		Check: func() (bool, string, error) {
			if turns == 1 {
				return false, "failed check", nil
			}
			return true, "", nil
		},
	}
	res, err := r.Run(ledger.Attempt{Profile: chosen}, "brief", "")
	if err != nil || turns != 2 || res.Record.Outcome != ledger.OutcomeDone {
		t.Fatalf("rounds made %d turns and ended with %+v, err %v", turns, res.Record, err)
	}
}

func environmentNeed() ledger.Need {
	return ledger.Need{
		Kind:    ledger.NeedEnvironment,
		Summary: "Two commands are missing",
		What:    "Added them to the shell declaration.",
		Why:     "The turn needs the shell reloaded.",
		Tools:   []string{"bash", "kindling-test-tool"},
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
