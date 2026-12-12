package roles

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	nit      = `{"at":{"path":"main.go","line":2},"severity":"nit","origin":"new","ground":null,"carries":null,"body":"A small improvement."}`
	blocking = `{"at":{"path":"main.go","line":2},"severity":"blocking","origin":"new","ground":"regression","carries":null,"body":"The old input now fails."}`
	carried  = `{"at":{"path":"main.go","line":2},"severity":"blocking","origin":"unresolved","ground":"regression","carries":"2","body":"The old input still fails."}`
)

// followUp is a complete, valid follow-up that is not a task.
const followUp = `{"key":"parse-empty-input","title":"Follow up","body":"The work.","kind":"design","areas":[],"parent":null,"parent_draft":null,"accepts":null,"after":[],"blocked_by":[],"blocks":[]}`

func reviewResult(verdict string, findings ...string) string {
	return `{"verdict":"` + verdict + `","summary":"The review.","findings":[` +
		strings.Join(findings, ",") + `],"follow_ups":[]}`
}

func TestValidateReviewer(t *testing.T) {
	role := loadRole(t, "reviewer")
	later := Context{LaterRound: true, EarlierBlocking: []int{2, 4}}
	approve := reviewResult("approve", nit)
	cases := []struct {
		name   string
		result string
		ctx    Context
		paths  []string
	}{
		{name: "approve with nit", result: approve},
		{name: "changes with a new blocker", result: reviewResult("changes", blocking)},
		{name: "later review carrying blocker", result: reviewResult("changes", carried), ctx: later},
		{name: "changes with only nits", result: reviewResult("changes", nit), paths: []string{"verdict"}},
		{name: "design with only nits", result: reviewResult("design", nit), paths: []string{"verdict"}},
		{name: "blocking without ground", result: reviewResult("changes", strings.Replace(blocking, `"regression"`, "null", 1)), paths: []string{"findings[0].ground"}},
		{name: "nit with ground", result: reviewResult("approve", strings.Replace(nit, `"ground":null`, `"ground":"rule"`, 1)), paths: []string{"findings[0].ground"}},
		{name: "unresolved on first review", result: reviewResult("changes", carried), paths: []string{"findings[0].origin"}},
		{name: "carries earlier nonblocking finding", result: reviewResult("changes", strings.Replace(carried, `"carries":"2"`, `"carries":"1"`, 1)), ctx: later, paths: []string{"findings[0].carries"}},
		{name: "carries nondecimal number", result: reviewResult("changes", strings.Replace(carried, `"carries":"2"`, `"carries":"2.0"`, 1)), ctx: later, paths: []string{"findings[0].carries"}},
		{name: "unknown property", result: strings.Replace(approve, `"summary"`, `"unknown"`, 1), paths: []string{"summary", "unknown"}},
		{name: "missing property", result: strings.Replace(approve, `"summary":"The review.",`, "", 1), paths: []string{"summary"}},
		{name: "unknown verdict", result: reviewResult("reject", nit), paths: []string{"verdict"}},
		{name: "zero issue number", result: strings.Replace(approve, `"follow_ups":[]`, `"follow_ups":[`+strings.Replace(followUp, `"blocked_by":[]`, `"blocked_by":[0]`, 1)+`]`, 1), paths: []string{"follow_ups[0].blocked_by[0]"}},
		{name: "noninteger location", result: strings.Replace(approve, `"line":2`, `"line":2.0`, 1), paths: []string{"findings[0].at.line"}},
		{name: "multiple findings in one refusal", result: reviewResult("changes", strings.Replace(nit, `"ground":null`, `"ground":"rule"`, 1)), paths: []string{"findings[0].ground", "verdict"}},
		{name: "multiple documents", result: approve + " {}", paths: []string{"$"}},
		{name: "malformed UTF-8", result: strings.Replace(approve, "The review.", "\xff", 1), paths: []string{"$"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, role.Validate([]byte(tc.result), tc.ctx), tc.paths...)
		})
	}
}

func TestValidateImplementer(t *testing.T) {
	role := loadRole(t, "implementer")
	const done = `{"status":"done","summary":"The change.","commit":{"subject":"Fix the input","body":"The old input fails."},"risks":[],"follow_ups":[],"need":null,"met":null}`
	const stopped = `{"status":"stopped","summary":null,"commit":null,"risks":null,"follow_ups":null,"need":null,"met":null}`
	const metResult = `{"status":"met","summary":null,"commit":null,"risks":null,"follow_ups":null,"need":null,"met":{"account":"Already done.","references":["roles/common.md"]}}`
	const epic = `{"key":"input-epic","title":"Epic","body":"The work.","kind":"epic","areas":["area/roles"],"parent":12,"parent_draft":null,"accepts":null,"after":[],"blocked_by":[3],"blocks":[4]}`
	const acceptance = `{"key":"input-acceptance","title":"Accept","body":"The work.","kind":"task","areas":[],"parent":null,"parent_draft":"input-epic","accepts":"yes","after":["input-epic"],"blocked_by":[],"blocks":[]}`
	withFollowUps := func(followUps ...string) string {
		return strings.Replace(done, `"follow_ups":[]`, `"follow_ups":[`+strings.Join(followUps, ",")+`]`, 1)
	}
	const environment = `{"kind":"environment","missing":"A tool","blocks":null,"why":null,"issue":null,"commands":["tool"],"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"steps":null}`
	const handover = `{"kind":"handover","missing":"A fix","blocks":null,"why":null,"issue":null,"commands":null,"tried":"Tried the focused check.","state":"The check still fails.","concluded":"The input is empty.","suggest":"retry","category":null,"steps":null}`
	withNeed := func(result, need string) string {
		return strings.Replace(result, `"need":null`, `"need":`+need, 1)
	}
	cases := []struct {
		name   string
		result string
		paths  []string
	}{
		{name: "complete done result", result: done},
		{name: "prose exceeds declared cap", result: strings.Replace(done, "The change.", strings.Repeat("é", 2001), 1), paths: []string{"summary"}},
		{name: "line contains a tab", result: strings.Replace(done, `"risks":[]`, `"risks":["has\ta tab"]`, 1), paths: []string{"risks[0]"}},
		{name: "commit contains a directive", result: strings.Replace(done, "The old input fails.", "The old input fails. [skip ci]", 1), paths: []string{"commit"}},
		{name: "commit missing subject", result: strings.Replace(done, `"subject":"Fix the input",`, "", 1), paths: []string{"commit.subject"}},
		{name: "done with need", result: withNeed(done, environment), paths: []string{"need"}},
		{name: "stopped without need", result: stopped, paths: []string{"need"}},
		{name: "environment with commands", result: withNeed(stopped, environment)},
		{name: "environment with empty commands", result: withNeed(stopped, strings.Replace(environment, `["tool"]`, "[]", 1)), paths: []string{"need.commands"}},
		{name: "environment with null commands", result: withNeed(stopped, strings.Replace(environment, `["tool"]`, "null", 1)), paths: []string{"need.commands"}},
		{name: "done with every follow-up field", result: withFollowUps(epic, acceptance)},
		{name: "accepts on a non-task", result: withFollowUps(strings.Replace(followUp, `"accepts":null`, `"accepts":"no"`, 1)), paths: []string{"follow_ups[0].accepts"}},
		{name: "task without accepts", result: withFollowUps(strings.Replace(followUp, `"kind":"design"`, `"kind":"task"`, 1)), paths: []string{"follow_ups[0].accepts"}},
		{name: "met with references", result: metResult},
		{name: "met without a reference", result: strings.Replace(metResult, `["roles/common.md"]`, `[]`, 1), paths: []string{"met.references"}},
		{name: "met without met", result: strings.Replace(metResult, `"met":{"account":"Already done.","references":["roles/common.md"]}`, `"met":null`, 1), paths: []string{"met"}},
		{name: "done with met", result: strings.Replace(done, `"met":null`, `"met":{"account":"Already done.","references":["roles/common.md"]}`, 1), paths: []string{"met"}},
		{name: "handover with blocks", result: withNeed(stopped, strings.Replace(handover, `"blocks":null`, `"blocks":"The work."`, 1)), paths: []string{"need.blocks"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, role.Validate([]byte(tc.result), Context{}), tc.paths...)
		})
	}
}

func TestValidateCommitReportsConstructorRefusal(t *testing.T) {
	role := loadRole(t, "implementer")
	result := document{
		"status": "done", "summary": "The change.",
		"commit": document{"subject": "Fix the input", "body": "Some prose.\nCo-authored-by: Name <n@example.com>"},
		"risks":  []any{}, "follow_ups": []any{}, "need": nil, "met": nil,
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	err = role.Validate(data, Context{})
	assertProblems(t, err, "commit")
	if err == nil || !strings.Contains(err.Error(), "co-author directive") {
		t.Errorf("repair should explain the commit refusal, got %v", err)
	}
}

func assertProblems(t *testing.T, err error, want ...string) {
	t.Helper()
	if len(want) == 0 {
		if err != nil {
			t.Errorf("wanted a valid result, got %v", err)
		}
		return
	}
	var invalid *Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("wanted problems at %v, got %v", want, err)
	}
	var got []string
	for _, problem := range invalid.Problems {
		got = append(got, problem.Path)
		if !strings.Contains(invalid.Error(), problem.Path+": "+problem.Message) {
			t.Errorf("repair message omits %+v", problem)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("wanted problems at %v, got %v\n%v", want, got, invalid)
	}
}

func journeyResult(outcomes, surprises []string, failedState string) string {
	return `{"outcomes":[` + strings.Join(outcomes, ",") + `],"surprises":[` + strings.Join(surprises, ",") + `],"failed_state":` + failedState + `}`
}

func journeyOutcome(status, calls string) string {
	return `{"expected":"The node joins.","status":"` + status + `","calls":[` + calls + `],"observed":"The user saw it."}`
}

// journeySurprise builds a surprise; call, explains and reproduced are JSON.
func journeySurprise(call, severity, explains, repeated, reproduced string) string {
	return `{"call":` + call + `,"observed":"A.","expected":"B.","severity":"` + severity + `","explains":[` + explains + `],"repeated":"` + repeated + `","reproduced":` + reproduced + `}`
}

func TestValidateJourneyRunner(t *testing.T) {
	role := loadRole(t, "journey-runner")
	ctx := Context{CallKinds: map[int]string{1: "user", 2: "setup", 3: "world"}}
	const state = `"Read the status at call 2."`
	one := func(outcome string, surprises ...string) string {
		return journeyResult([]string{outcome}, surprises, state)
	}
	pass := journeyOutcome("pass", `"1"`)
	fail := journeyOutcome("fail", `"1"`)
	unreached := journeyOutcome("unreached", `"2"`)
	gap := journeySurprise(`"1"`, "blocking", `"1"`, "yes", `"yes"`)
	// An unattemptable step: no call exists and nothing was repeated.
	noCall := journeySurprise(`null`, "blocking", `"1"`, "no", `null`)
	warning := journeySurprise(`"1"`, "nonblocking", ``, "yes", `"yes"`)
	cases := []struct {
		name   string
		result string
		paths  []string
	}{
		{name: "pass citing a user call", result: journeyResult([]string{pass}, nil, "null")},
		{name: "pass citing only a setup call", result: journeyResult([]string{journeyOutcome("pass", `"2"`)}, nil, "null"), paths: []string{"outcomes[0].calls", "outcomes[0].calls[0]"}},
		{name: "pass citing only a world call", result: journeyResult([]string{journeyOutcome("pass", `"3"`)}, nil, "null"), paths: []string{"outcomes[0].calls", "outcomes[0].calls[0]"}},
		{name: "pass citing a user and a world call", result: journeyResult([]string{journeyOutcome("pass", `"1","3"`)}, nil, "null"), paths: []string{"outcomes[0].calls[1]"}},
		{name: "fail citing a user and a setup call", result: one(journeyOutcome("fail", `"1","2"`), gap), paths: []string{"outcomes[0].calls[1]"}},
		{name: "pass without calls", result: journeyResult([]string{journeyOutcome("pass", ``)}, nil, "null"), paths: []string{"outcomes[0].calls"}},
		{name: "unreached citing a setup call", result: one(unreached, gap)},
		{name: "unreached without calls and a null call", result: one(journeyOutcome("unreached", ``), noCall)},
		{name: "unreached without a surprise", result: one(unreached), paths: []string{"outcomes[0]"}},
		{name: "fail with only a nonblocking surprise", result: one(fail, warning), paths: []string{"outcomes[0]"}},
		{name: "pass with a nonblocking surprise", result: one(pass, warning)},
		{name: "blocking surprise without an affected outcome", result: one(pass, journeySurprise(`"1"`, "blocking", ``, "no", `null`)), paths: []string{"surprises[0].explains"}},
		{name: "citation absent from the record", result: one(journeyOutcome("unreached", `"9"`), gap), paths: []string{"outcomes[0].calls[0]"}},
		{name: "citation not decimal", result: journeyResult([]string{journeyOutcome("pass", `"1","1.0"`)}, nil, "null"), paths: []string{"outcomes[0].calls[1]"}},
		{name: "fail without failed state", result: journeyResult([]string{fail}, []string{gap}, "null"), paths: []string{"failed_state"}},
		{name: "unreached without failed state", result: journeyResult([]string{unreached}, []string{gap}, "null"), paths: []string{"failed_state"}},
		{name: "surprise without failed state", result: journeyResult([]string{pass}, []string{warning}, "null"), paths: []string{"failed_state"}},
		{name: "surprise with failed state", result: one(pass, warning)},
		{name: "surprise at a call absent from the record", result: one(pass, journeySurprise(`"7"`, "nonblocking", ``, "no", `null`)), paths: []string{"surprises[0].call"}},
		{name: "unrepeated surprise", result: one(pass, journeySurprise(`"1"`, "nonblocking", ``, "no", `null`))},
		{name: "reproduced without a repeat", result: one(pass, journeySurprise(`"1"`, "nonblocking", ``, "no", `"yes"`)), paths: []string{"surprises[0].reproduced"}},
		{name: "repeat without reproduced", result: one(pass, journeySurprise(`"1"`, "nonblocking", ``, "yes", `null`)), paths: []string{"surprises[0].reproduced"}},
		{
			name:   "a second independent gap needs its own surprise",
			result: journeyResult([]string{journeyOutcome("fail", `"1"`), unreached}, []string{gap}, state),
			paths:  []string{"outcomes[1]"},
		},
		{
			name: "two independent gaps each explained",
			result: journeyResult([]string{journeyOutcome("fail", `"1"`), unreached},
				[]string{gap, journeySurprise(`null`, "blocking", `"2"`, "no", `null`)}, state),
		},
		{
			name: "one surprise explains outcomes that share a cause",
			result: journeyResult([]string{journeyOutcome("fail", `"1"`), unreached},
				[]string{journeySurprise(`"1"`, "blocking", `"1","2"`, "yes", `"yes"`)}, state),
		},
		{name: "explains a passing outcome", result: journeyResult([]string{pass, fail}, []string{journeySurprise(`"1"`, "blocking", `"1","2"`, "no", `null`)}, state), paths: []string{"surprises[0].explains[0]"}},
		{name: "explains an outcome past the list", result: one(fail, journeySurprise(`"1"`, "blocking", `"1","2"`, "no", `null`)), paths: []string{"surprises[0].explains[1]"}},
		{name: "explains with a nondecimal position", result: one(fail, journeySurprise(`"1"`, "blocking", `"1","1.0"`, "no", `null`)), paths: []string{"surprises[0].explains[1]"}},
		{name: "nonblocking surprise explains an outcome", result: one(fail, journeySurprise(`"1"`, "nonblocking", `"1"`, "no", `null`)), paths: []string{"surprises[0].explains[0]", "outcomes[0]"}},
		{name: "null call on a nonblocking surprise", result: one(pass, journeySurprise(`null`, "nonblocking", ``, "no", `null`)), paths: []string{"surprises[0].call"}},
		{name: "null call that was reproduced", result: one(unreached, journeySurprise(`null`, "blocking", `"1"`, "yes", `"yes"`)), paths: []string{"surprises[0].call"}},
		{name: "null call that explains a failed outcome", result: one(fail, noCall), paths: []string{"surprises[0].call"}},
		{name: "null call that explains nothing", result: one(pass, journeySurprise(`null`, "blocking", ``, "no", `null`)), paths: []string{"surprises[0].call", "surprises[0].explains"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, role.Validate([]byte(tc.result), ctx), tc.paths...)
		})
	}
}
