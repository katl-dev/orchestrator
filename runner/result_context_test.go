package runner

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

const (
	checkedSite  = `[{"path":"flake.lock","line":1}]`
	duplicateKey = `"fix-parser"`
)

func checkerLeaseContext(t *testing.T) *controlplane.ResultContext {
	t.Helper()
	site, err := field.NewLocation("flake.lock", 1, func(string) (int, bool) { return 1, true })
	if err != nil {
		t.Fatal(err)
	}
	return &controlplane.ResultContext{
		Elsewhere:    [][]field.Location{{site}, nil, nil},
		OpenIssues:   [][]int{nil, {123}},
		FollowUpKeys: []string{"fix-parser"},
	}
}

func checkedFinding(number, confirmed, duplicate string) string {
	return fmt.Sprintf(`{"finding":%q,"holds":"yes","reason":"I verified the code.","origin":"change","trigger":"ordinary","consequence":"wrong_result","confirmed":%s,"duplicate":%s,"group":null}`, number, confirmed, duplicate)
}

func checkerBody(checks ...string) string {
	return `{"checks":[` + strings.Join(checks, ",") + `]}`
}

func reviewerBody(carries string) string {
	return reviewBody(reviewerFinding(carries))
}

func reviewBody(findings ...string) string {
	return `{"summary":"The review.","findings":[` + strings.Join(findings, ",") + `],"open_decision":null}`
}

func reviewerFinding(carries string) string {
	return `{"question":"defect","at":{"path":"flake.lock","line":1},"origin":"change","trigger":"ordinary","consequence":"wrong_result","effect":"The input fails.","on_main":"The input succeeds.","elsewhere":[],"evidence":"The changed parser rejects empty input.","edit":null,"title":"Handle empty input","done_when":"Empty input succeeds.","carries":` + carries + `}`
}

func checkStoredReviewResult(t *testing.T, sys *leaseTestSystem, r *Runner, id, body string, outcome measures.Outcome) {
	t.Helper()
	uploadOnce(t, r)
	syncOnce(t, r)
	result := sys.check(t, id, measures.StateEnded)
	if result.Outcome != outcome || string(result.Result) != body {
		t.Fatalf("stored result = %s %s, want %s %s", result.Outcome, result.Result, outcome, body)
	}
}

// Discarding empty finding entries changes the valid range. Flattening sites
// or ignoring the keys would allow confirmations or duplicates out of scope.
// Skipping checkout validation for risky reviews would accept missing files
// and misquoted edits.
func TestRunnerValidatesWithLeaseResultContext(t *testing.T) {
	bin := buildHarnessExecutable(t)
	checker := checkerLeaseContext(t)
	later := &controlplane.ResultContext{LaterRound: true, EarlierFindings: 2}
	first := checkedFinding("1", checkedSite, duplicateKey)
	second := checkedFinding("2", "[]", "null")
	third := checkedFinding("3", "[]", "null")
	validChecks := checkerBody(first, second, third)
	pastEnd, err := field.NewLocation("flake.lock", 2, func(string) (int, bool) { return 2, true })
	if err != nil {
		t.Fatal(err)
	}
	mainSite := &controlplane.ResultContext{Elsewhere: [][]field.Location{{pastEnd}, nil, nil}, FollowUpKeys: []string{"fix-parser"}}
	missingFile := strings.Replace(reviewerBody("null"), "flake.lock", "missing.go", 1)
	misquotedEdit := strings.Replace(reviewerBody("null"), `"wrong_result"`, `"cosmetic"`, 1)
	misquotedEdit = strings.Replace(misquotedEdit, `"edit":null`, `"edit":[{"at":{"path":"flake.lock","line":1},"text":"[]","replace":["{}"]}]`, 1)
	for _, tc := range []struct {
		name, role, body string
		resultContext    *controlplane.ResultContext
		outcome          measures.Outcome
	}{
		{"three findings and a known key", "checker", validChecks, checker, measures.OutcomeDone},
		{"listed main site outside the checkout", "checker", strings.Replace(validChecks, `"line":1`, `"line":2`, 1), mainSite, measures.OutcomeDone},
		{"missing finding", "checker", checkerBody(first, second), checker, measures.OutcomeFailed},
		{"out-of-range finding", "checker", checkerBody(first, second, third, checkedFinding("4", "[]", "null")), checker, measures.OutcomeFailed},
		{"site belongs to another finding", "checker", checkerBody(first, checkedFinding("2", checkedSite, "null"), third), checker, measures.OutcomeFailed},
		{"issue listed for this finding", "checker", checkerBody(first, checkedFinding("2", "[]", `"#123"`), third), checker, measures.OutcomeDone},
		{"issue listed for another finding", "checker", checkerBody(checkedFinding("1", checkedSite, `"#123"`), second, third), checker, measures.OutcomeFailed},
		{"unknown follow-up key", "checker", checkerBody(checkedFinding("1", checkedSite, `"unknown"`), second, third), checker, measures.OutcomeFailed},
		{"later review carries an earlier finding", "reviewer", reviewerBody(`"2"`), later, measures.OutcomeDone},
		{"later review carries an out-of-range finding", "reviewer", reviewerBody(`"3"`), later, measures.OutcomeFailed},
		{"later risky review carries an earlier finding", "risky-change-reviewer", reviewerBody(`"2"`), later, measures.OutcomeDone},
		{"later risky review carries an out-of-range finding", "risky-change-reviewer", reviewerBody(`"3"`), later, measures.OutcomeFailed},
		{"risky review names a missing file", "risky-change-reviewer", missingFile, nil, measures.OutcomeFailed},
		{"risky review misquotes the head", "risky-change-reviewer", misquotedEdit, nil, measures.OutcomeFailed},
		{"first review tries to carry a finding", "reviewer", reviewerBody(`"1"`), &controlplane.ResultContext{}, measures.OutcomeFailed},
		{"later review with no earlier findings", "reviewer", reviewerBody("null"), &controlplane.ResultContext{LaterRound: true}, measures.OutcomeDone},
		{"context absent for review", "reviewer", reviewerBody("null"), nil, measures.OutcomeDone},
		{"context absent for carries", "reviewer", reviewerBody(`"1"`), nil, measures.OutcomeFailed},
		{"context absent for checks", "checker", validChecks, nil, measures.OutcomeFailed},
		{"zero location from store", "reviewer", reviewerResult, &controlplane.ResultContext{Elsewhere: [][]field.Location{{{}}}}, measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			harness := fake.New(bin, resultScript(t, tc.body))
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
			sys.wantRoleWithContext(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}, tc.role, tc.resultContext)
			syncOnce(t, r)
			waitForAttempts(t, r)
			checkStoredReviewResult(t, sys, r, onlyReport(t, r).GetAttemptId(), tc.body, tc.outcome)
		})
	}
}

// Mounting the right checkout is insufficient if collection still validates
// quotes against the writer's files.
func TestRunnerValidatesReviewQuotesAgainstLeaseCheckout(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		quote   string
		outcome measures.Outcome
	}{
		{"{}", measures.OutcomeDone},
		{"writer edit", measures.OutcomeFailed},
	} {
		t.Run(tc.quote, func(t *testing.T) {
			body := strings.Replace(reviewerBody("null"), `"wrong_result"`, `"cosmetic"`, 1)
			edit := fmt.Sprintf(`"edit":[{"at":{"path":"flake.lock","line":1},"text":%q,"replace":["[]"]}]`, tc.quote)
			body = strings.Replace(body, `"edit":null`, edit, 1)
			r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", fake.New(bin, resultScript(t, body))))
			repo := testRepo(t)
			lease := testLease("review-attempt", repo.main)
			if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
				t.Fatal(err)
			}
			writer, err := r.layout.ensureWorktree(t.Context(), lease.GetWorkItem(), repo.main)
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(writer, "flake.lock"), "writer edit\n")
			receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
			waitForAttempts(t, r)
			uploadOnce(t, r)
			result := onlyReport(t, r).GetResult()
			if result.GetOutcome() != string(tc.outcome) ||
				tc.outcome == measures.OutcomeDone && string(result.GetBody()) != body {
				t.Fatalf("review quoting %q produced %v, want %s", tc.quote, result, tc.outcome)
			}
		})
	}
}

// Keeping the context only in the prepared launch loses it when a new runner
// process adopts an already running unit.
func TestRunnerLeaseResultContextSurvivesAdoption(t *testing.T) {
	bin := buildHarnessExecutable(t)
	covered := architectureCorrection(roles.SpreadCitation{Candidate: "parser", Evidence: []string{"1.1", "2.1"}})
	number := 17
	covered.CoveredBy, covered.Correction = &number, nil
	for _, tc := range []struct {
		name, role, body string
		resultContext    *controlplane.ResultContext
		outcome          measures.Outcome
	}{
		{
			name:          "architecture window",
			role:          roles.ArchitectureRole,
			body:          windowArchitectureBody(covered),
			resultContext: windowArchitectureContext(),
			outcome:       measures.OutcomeDone,
		},
		{
			name:          "checker",
			role:          "checker",
			body:          checkerBody(checkedFinding("1", checkedSite, duplicateKey), checkedFinding("2", "[]", "null"), checkedFinding("3", "[]", "null")),
			resultContext: checkerLeaseContext(t),
			outcome:       measures.OutcomeDone,
		},
		{
			name:          "reviewer",
			role:          "reviewer",
			body:          reviewerBody(`"2"`),
			resultContext: &controlplane.ResultContext{LaterRound: true, EarlierFindings: 2},
			outcome:       measures.OutcomeDone,
		},
		{
			name:    "reviewer missing file",
			role:    "reviewer",
			body:    strings.Replace(reviewerBody("null"), "flake.lock", "missing.go", 1),
			outcome: measures.OutcomeFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			release := filepath.Join(t.TempDir(), "release")
			harness := fake.New(bin, resultScript(t, tc.body)).WithPause(pauseAfter, release)
			cfg := runnerConfig(t, sys.client, "a-token", harness)
			a := testRunner(t, cfg)
			units := a.units.(*processUnits)
			sys.wantRoleWithContext(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}, tc.role, tc.resultContext)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if err := a.sync(ctx); err != nil {
				t.Fatal(err)
			}
			id := onlyReport(t, a).GetAttemptId()
			waitUntil(t, "review unit to start", func() bool {
				state, err := units.state(ctx, unitPrefix+id)
				return err == nil && state.Active
			})
			stop()
			waitForAttempts(t, a)
			b := testRunner(t, cfg)
			b.units = units
			if err := b.adopt(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitForAttempts(t, b)
			checkStoredReviewResult(t, sys, b, id, tc.body, tc.outcome)
			if starts := units.startCount(unitPrefix + id); starts != 1 {
				t.Fatalf("unit started %d times, want one start", starts)
			}
		})
	}
}

// Skipping malformed fields or falling back to an empty context would accept
// this otherwise valid reviewer result.
func TestRunnerRejectsMalformedLeaseResultContext(t *testing.T) {
	harness := buildHarness(t)
	const badPath = "../model-supplied-path"
	for _, tc := range []struct {
		name, cause   string
		resultContext *apiv1.ResultContext
	}{
		{"negative count", "earlier_findings", &apiv1.ResultContext{LaterRound: true, EarlierFindings: -1}},
		{"positive count in first round", "earlier_findings", &apiv1.ResultContext{EarlierFindings: 1}},
		{
			"bad site path",
			"elsewhere[2].sites[0]",
			&apiv1.ResultContext{Elsewhere: []*apiv1.ResultContext_Finding{
				{},
				{},
				{Sites: []*apiv1.ResultContext_Finding_Site{{Path: badPath, Line: 1}}},
			}},
		},
		{
			"bad site line",
			"elsewhere[0].sites[0]",
			&apiv1.ResultContext{Elsewhere: []*apiv1.ResultContext_Finding{
				{Sites: []*apiv1.ResultContext_Finding_Site{{Path: "main.go", Line: 0}}},
			}},
		},
		{
			"zero open issue",
			"elsewhere[1].open_issues[1]",
			&apiv1.ResultContext{Elsewhere: []*apiv1.ResultContext_Finding{
				{},
				{OpenIssues: []int64{123, 0}},
			}},
		},
		{"empty follow-up key", "follow_up_keys[1]", &apiv1.ResultContext{FollowUpKeys: []string{"fix-parser", ""}}},
		{"zero spike dependant", "spike_dependants[1]", &apiv1.ResultContext{SpikeDependants: []int64{12, 0}}},
		{"zero release candidate", "release_candidates[1]", &apiv1.ResultContext{ReleaseCandidates: []int64{14, 0}}},
		{"negative release capacity", "release_capacity", &apiv1.ResultContext{ReleaseCapacity: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
			lease := testLease("review-attempt", testRepo(t).main)
			lease.ResultContext = tc.resultContext
			receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
			waitForAttempts(t, r)
			uploadOnce(t, r)
			if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeFailed) {
				t.Fatalf("outcome = %s, want failed", result.GetOutcome())
			}
			logged := log.String()
			if !strings.Contains(logged, "invalid lease result context") || !strings.Contains(logged, "attempt=review-attempt") ||
				!strings.Contains(logged, tc.cause) || strings.Contains(logged, badPath) {
				t.Fatalf("log = %q, want attempt and %s without the supplied path", logged, tc.cause)
			}
		})
	}
}

// Dropping the spike facts would let delivery accept a follow-up that names a
// dependant the brief never showed, or a second spike from a loop-filed one.
func TestDecodeResultContextKeepsSpikeFacts(t *testing.T) {
	got, err := decodeResultContext(&apiv1.ResultContext{
		SpikeDependants:  []int64{12, 20},
		SpikeFiledByLoop: true,
		RequiredSection:  "Done when",
	})
	if err != nil || !slices.Equal(got.SpikeDependants, []int{12, 20}) || !got.SpikeFiledByLoop || got.RequiredSection != "Done when" {
		t.Fatalf("decoded context = %+v, error %v", got, err)
	}
}

// Dropping or reordering the candidate numbers alters the grant facts.
func TestDecodeResultContextKeepsReleaseFacts(t *testing.T) {
	got, err := decodeResultContext(&apiv1.ResultContext{ReleaseCandidates: []int64{18, 14}, ReleaseCapacity: 3})
	if err != nil || !slices.Equal(got.ReleaseCandidates, []int{18, 14}) || got.ReleaseCapacity != 3 {
		t.Fatalf("decoded context = %+v, error %v", got, err)
	}
}
