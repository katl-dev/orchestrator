package author_test

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author/authortest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A template met result reaches kindling's met handling: it is verified against
// the default branch and the issue closes with the evidence. TestMetClosesWithEvidence
// runs the same path end to end; this holds the translation to the claim.
func TestTemplateMetResultBecomesAMetClaim(t *testing.T) {
	raw := mustTemplated(author.ImplementerResult{Status: ledger.OutcomeMet, Met: author.MetClaim{Account: "It is met.", Refs: []string{"docs/a.md"}}})
	got, problems := author.DecodeImplementer(authortest.Template(), json.RawMessage(raw), nil)
	if len(problems) != 0 || got.Status != ledger.OutcomeMet || got.Met.Account != "It is met." || !slices.Equal(got.Met.Refs, []string{"docs/a.md"}) {
		t.Errorf("result %+v, problems %q", got, problems)
	}
}

// A refused result gets one more round than the limit, with the problems and
// not a failed check as the reason. Wrong implementations: ending the attempt on
// the first refusal, telling the agent the checks failed, and running the checks
// on a result that was refused.
func TestRefusedImplementerResultGetsARound(t *testing.T) {
	good := doneJSON(t)
	var asked []string
	r, turns := refusingRounds(t, `{"status":"done"}`, good)
	attempt := r.Attempt
	r.Attempt = func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
		asked = append(asked, turn.Text)
		return attempt(rec, turn)
	}
	r.Check = func() (bool, string, error) {
		if *turns != 2 {
			t.Error("checked a refused result")
		}
		return true, "", nil
	}

	res, err := r.Run(ledger.Attempt{}, "brief", "")

	if err != nil || res.Record.Outcome != ledger.OutcomeDone || res.Record.Rounds != 2 || *turns != 2 {
		t.Fatalf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
	if res.Record.FixRounds == nil || *res.Record.FixRounds != 0 {
		t.Fatalf("result repair counted as a fix round: %+v", res.Record)
	}
	if !strings.Contains(asked[1], "summary: required property is missing") || strings.Contains(asked[1], "The checks failed") {
		t.Errorf("the second turn asked %q", asked[1])
	}
}

// A shared-template workflow-only answer must get a continuation with its
// route intact, even if the original session is unavailable. It cannot end
// the attempt or trigger checks on the unfinished work.
func TestKindlingContinuesWorkflowDiscovery(t *testing.T) {
	const discovery = `{"status":"workflow","summary":null,"commit":null,"risks":null,"decisions":null,"follow_ups":null,"need":null,"met":null,"journey":null,"workflow":{"start":"A running system","commands":"tool status","progress":"Status appears","errors":"Retry the connection","end":"Status is visible"}}`
	r, turns := refusingRounds(t, discovery, doneJSON(t))
	r.CanResume = func(string) bool { return false }
	attempt := r.Attempt
	r.Attempt = func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
		if *turns == 1 {
			for _, expected := range []string{"complete delivery", "tool status", "Retry the connection", "Status is visible", "null for the top-level workflow"} {
				if !strings.Contains(turn.Text, expected) {
					t.Errorf("continuation brief missing %q: %s", expected, turn.Text)
				}
			}
		}
		return attempt(rec, turn)
	}
	r.Check = func() (bool, string, error) {
		if *turns != 2 {
			t.Error("checked the unfinished workflow discovery")
		}
		return true, "", nil
	}
	res, err := r.Run(ledger.Attempt{}, "brief", "")
	if err != nil || res.Record.Outcome != ledger.OutcomeDone || *turns != 2 || res.Record.FixRounds == nil || *res.Record.FixRounds != 0 {
		t.Fatalf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
}

func TestRefusedImplementerResultsNameResultValidation(t *testing.T) {
	t.Run("the same refusal twice", func(t *testing.T) {
		r, _ := refusingRounds(t, `{"status":"done"}`)
		res, err := r.Run(ledger.Attempt{}, "brief", "")
		if err != nil || res.Record.Outcome != ledger.OutcomeNoProgress || !strings.Contains(res.Record.Detail, "the same result validation failure twice in a row") {
			t.Errorf("attempt %+v, err %v", res.Record, err)
		}
	})
	// A repaired result that is refused again ends the attempt, whatever rounds
	// the limit leaves. Wrong implementation: the limit alone ends it, so the
	// refusal that differs from the last starts a third turn.
	t.Run("a second refusal that differs ends the attempt", func(t *testing.T) {
		r, turns := refusingRounds(t, `{"status":"done","x":1}`, `{"status":"stopped","y":1}`, doneJSON(t))
		r.Max = 3

		res, err := r.Run(ledger.Attempt{}, "brief", "")
		if err != nil || res.Record.Outcome != ledger.OutcomeChecksFailed || *turns != 2 || !res.Record.Refused ||
			!strings.HasPrefix(res.Record.Detail, "result validation refused the result after 2 rounds: ") {
			t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
		}
	})
	t.Run("a check failure at the round limit is not a refusal", func(t *testing.T) {
		r, turns := refusingRounds(t, doneJSON(t))
		r.Max = 1
		r.Check = func() (bool, string, error) { return false, "fail A", nil }

		res, err := r.Run(ledger.Attempt{}, "brief", "")
		if err != nil || res.Record.Outcome != ledger.OutcomeChecksFailed || *turns != 1 || res.Record.Refused ||
			res.Record.FixRounds == nil || *res.Record.FixRounds != 0 {
			t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
		}
	})
	t.Run("a failed check is still a check failure", func(t *testing.T) {
		r, _ := refusingRounds(t, doneJSON(t))
		r.Max = 3
		r.Check = func() (bool, string, error) { return false, "fail A", nil }

		res, err := r.Run(ledger.Attempt{}, "brief", "")
		if err != nil || res.Record.Outcome != ledger.OutcomeNoProgress || res.Record.Detail != "the same check failure twice in a row" {
			t.Errorf("attempt %+v, err %v", res.Record, err)
		}
	})
}

// A reload between two identical check failures is not progress. Wrong
// implementation: a reload that resets the report the next failure is compared
// with.
func TestReloadBetweenIdenticalCheckFailuresIsNoProgress(t *testing.T) {
	need := ledger.Need{Kind: ledger.NeedEnvironment, Summary: "jq is missing", What: "jq is missing", Why: "needed", Tools: []string{"jq"}}
	results := []string{doneJSON(t), mustTemplated(author.ImplementerResult{Status: "stopped", Need: need}), doneJSON(t)}
	r, turns := refusingRounds(t, results...)
	r.Max, r.Reloads = 3, 1
	r.Reload = func([]string) (string, error) { return "reloaded", nil }
	r.Check = func() (bool, string, error) { return false, "fail X", nil }

	res, err := r.Run(ledger.Attempt{}, "brief", "")

	if err != nil || res.Record.Outcome != ledger.OutcomeNoProgress || *turns != 3 {
		t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
}

// A follow-up a fixer marked as touching kindling/ keeps the mark when the
// implementer returns it unchanged, though its text does not name the path.
// Wrong implementation: recomputing the flag from the text alone, which drops
// the issue's p0 priority at filing.
func TestCarriedFollowUpKeepsItsKindlingMark(t *testing.T) {
	kept := leaseDraft()
	kept.KindlingChange = true
	other := tableDraft()
	raw := doneJSON(t, followUpJSON(kept.Key, issue.DraftTask, map[string]any{"title": kept.Title, "body": kept.Body}),
		followUpJSON(other.Key, issue.DraftTask, map[string]any{"title": other.Title, "body": other.Body}))

	got, problems := author.DecodeImplementer(authortest.Template(), json.RawMessage(raw), []issue.Draft{kept, other})

	if len(problems) != 0 || len(got.Drafts) != 2 || !got.Drafts[0].KindlingChange || got.Drafts[1].KindlingChange {
		t.Errorf("drafts %s, problems %q", marshal(t, got.Drafts), problems)
	}
	if again, _ := author.DecodeImplementer(authortest.Template(), json.RawMessage(raw), nil); again.Drafts[0].KindlingChange {
		t.Error("a follow-up with no recorded mark was marked")
	}
}

// A result that translates but cannot be filed goes back with the filing
// problem and not as a failed check.
func TestRefusedDraftsAreNotReportedAsFailedChecks(t *testing.T) {
	var asked []string
	r, turns := refusingRounds(t, doneJSON(t), doneJSON(t))
	attempt := r.Attempt
	r.Attempt = func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
		asked = append(asked, turn.Text)
		return attempt(rec, turn)
	}
	r.Max = 3
	r.Validate = func(author.ImplementerResult, json.RawMessage) (string, error) {
		if *turns == 1 {
			return "Your result's drafts cannot be filed: too many.", nil
		}
		return "", nil
	}

	res, err := r.Run(ledger.Attempt{}, "brief", "")

	if err != nil || res.Record.Outcome != ledger.OutcomeDone || len(asked) != 2 ||
		!strings.Contains(asked[1], "too many") || strings.Contains(asked[1], "The checks failed") {
		t.Errorf("attempt %+v, err %v, asked %q", res.Record, err, asked)
	}
}

// A follow-up returned unchanged keeps the recorded classification in both
// directions, and one whose text changed is classified from its current text.
// Wrong implementations: ORing the stored mark with the text, which promotes a
// draft a fixer cleared and keeps a mark whose scope is gone.
func TestCarriedKindlingMarkFollowsTheRecordedBooleanOnlyWhenUnchanged(t *testing.T) {
	decode := func(t *testing.T, stored issue.Draft, title, body string) bool {
		t.Helper()
		raw := doneJSON(t, followUpJSON(stored.Key, issue.DraftTask, map[string]any{"title": title, "body": body}))
		got, problems := author.DecodeImplementer(authortest.Template(), json.RawMessage(raw), []issue.Draft{stored})
		if len(problems) != 0 || len(got.Drafts) != 1 {
			t.Fatalf("drafts %s, problems %q", marshal(t, got.Drafts), problems)
		}
		return got.Drafts[0].KindlingChange
	}
	t.Run("a stored false stays false though the body names the path", func(t *testing.T) {
		d := leaseDraft()
		d.Body += " Follow the pattern in kindling/internal/control."
		d.KindlingChange = false
		if decode(t, d, d.Title, d.Body) {
			t.Error("promoted a draft the fixer cleared")
		}
	})
	t.Run("a stored true stays true though the text does not name the path", func(t *testing.T) {
		d := leaseDraft()
		d.KindlingChange = true
		if !decode(t, d, d.Title, d.Body) {
			t.Error("dropped a recorded mark")
		}
	})
	t.Run("a revised body is classified from its text", func(t *testing.T) {
		d := leaseDraft()
		d.Body += " Touches kindling/README.md."
		d.KindlingChange = true
		if decode(t, d, d.Title, "A body that no longer names the path.") {
			t.Error("kept a stored mark for revised work")
		}
	})
}

// Two consecutive refusals end the attempt even when different stages refuse
// them and the example configuration's round limit remains. Wrong
// implementation: counting only decode refusals, so a repair that decodes and
// is refused by validate starts a third turn.
func TestRefusalsAcrossStagesEndTheAttempt(t *testing.T) {
	unknown := doneJSON(t, followUpJSON("t", issue.DraftTask, map[string]any{"parent_draft": "nowhere"}))
	task := followUpJSON("a", issue.DraftTask, nil)
	epicParent := doneJSON(t, task, followUpJSON("b", issue.DraftTask, map[string]any{"parent_draft": "a"}))
	r, turns := refusingRounds(t, unknown, epicParent, doneJSON(t))
	r.Max = 3
	r.Validate = func(res author.ImplementerResult, _ json.RawMessage) (string, error) {
		if len(res.Drafts) > 1 && res.Drafts[1].ParentDraft != 0 {
			return jobs.RepairBrief([]string{"follow_ups[1].parent_draft: the parent must be an epic"}, "result"), nil
		}
		return "", nil
	}

	res, err := r.Run(ledger.Attempt{}, "brief", "")

	if err != nil || *turns != 2 || res.Record.Outcome != ledger.OutcomeChecksFailed ||
		!strings.HasPrefix(res.Record.Detail, "result validation refused the result after 2 rounds: ") {
		t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
}

// An invalid need shares the implementer's one repair with template validation.
// A separate retry for the need lets the resumable session start a third turn.
func TestNeedRefusalsShareTheImplementerRepair(t *testing.T) {
	need := ledger.Need{Kind: ledger.NeedEnvironment, Summary: "Tool is missing", Tools: []string{"go test"}}
	invalidName := templated(t, author.ImplementerResult{Status: "stopped", Need: need})
	emptyCommands := strings.Replace(invalidName, `"commands":["go test"]`, `"commands":[]`, 1)
	for _, tc := range []struct {
		name, first, second, firstProblem, secondProblem string
	}{
		{"template then need", emptyCommands, invalidName, "need.commands:", `"go test" is not a command name`},
		{"need then template", invalidName, emptyCommands, `"go test" is not a command name`, "need.commands:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, turns := refusingRounds(t, tc.first, tc.second, doneJSON(t))
			r.Max, r.Reloads = 3, 1
			r.Reload = func([]string) (string, error) {
				t.Fatal("reloaded the shell for an invalid need")
				return "", nil
			}
			attempt := r.Attempt
			r.Attempt = func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
				if *turns == 1 && (turn.Session != "s1" || !strings.Contains(turn.Text, tc.firstProblem)) {
					t.Fatalf("repair turn = %+v", turn)
				}
				return attempt(rec, turn)
			}

			res, err := r.Run(ledger.Attempt{}, "brief", "")

			if err != nil || *turns != 2 || res.Record.Outcome != ledger.OutcomeChecksFailed ||
				!strings.HasPrefix(res.Record.Detail, "result validation refused the result after 2 rounds: ") ||
				!strings.Contains(res.Record.Detail, tc.secondProblem) {
				t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
			}
		})
	}
}

func mustTemplated(r author.ImplementerResult) string {
	s, err := authortest.Render(r)
	if err != nil {
		panic(err)
	}
	return s
}

func leaseDraft() issue.Draft {
	return issue.Draft{
		Key:   "lease-parser",
		Title: "Parse the lease file",
		Kind:  issue.DraftTask,
		Body:  formBody("Read leases from disk and reject malformed entries before scheduling.", "the lease parser rejects a truncated entry."),
	}
}

func tableDraft() issue.Draft {
	return issue.Draft{
		Key:   "status-table",
		Title: "Render the status table",
		Kind:  issue.DraftTask,
		Body:  formBody("Print attempts as columns in the terminal with a width limit.", "the table fits eighty columns."),
	}
}

func formBody(what, done string) string {
	return what + "\n\n**Done when:** " + done + "\n\n**Design:** docs/design/issues.md\n"
}

func followUpJSON(key, kind string, extra map[string]any) map[string]any {
	f := map[string]any{
		"key":          key,
		"title":        "Do " + key + " in the scheduler",
		"body":         formBody("Work on "+key+" for the scheduler.", key+" is done."),
		"kind":         kind,
		"areas":        []string{},
		"parent":       nil,
		"parent_draft": nil,
		"after":        []string{},
		"blocked_by":   []int{},
		"blocks":       []int{},
		"workflow":     nil,
	}
	maps.Copy(f, extra)
	return f
}

func refusingRounds(t *testing.T, results ...string) (author.Rounds, *int) {
	t.Helper()
	var turns int
	return author.Rounds{
		Max:          1,
		Role:         config.RoleImplementer,
		CanResume:    func(string) bool { return true },
		RefusalRound: true,
		Decode: func(raw json.RawMessage) (author.ImplementerResult, []string) {
			return author.DecodeImplementer(authortest.Template(), raw, nil)
		},
		Attempt: func(_ *ledger.Attempt, _ jobs.Turn) (jobs.Reply, error) {
			turns++
			return jobs.Reply{Session: "s1", Result: json.RawMessage(results[min(turns, len(results))-1])}, nil
		},
		Check: func() (bool, string, error) { return true, "", nil },
	}, &turns
}
