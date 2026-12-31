package runner

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

func windowArchitectureContext() *controlplane.ResultContext {
	return &controlplane.ResultContext{
		RequiredSection: "Acceptance",
		Architecture: &roles.ArchitectureContext{
			Window: true,
			Candidates: []roles.SpreadEvidence{{
				ID:      "parser",
				Measure: roles.SpreadCoupledUnits,
				Sites:   map[string]string{"1": "a-commit", "2": "b-commit"},
				WindowSites: map[string]roles.SpreadEvidenceSite{
					"1.1": {Commit: "a-commit", Path: "parse.go", File: "parse.go", Side: roles.SpreadFirstSide},
					"1.2": {Commit: "a-commit", Path: "reader.go", File: "reader.go", Side: roles.SpreadSecondSide},
					"2.1": {Commit: "b-commit", Path: "reader.go", File: "reader.go", Side: roles.SpreadSecondSide},
				},
				Matches: map[int]bool{17: true},
			}},
		},
	}
}

func windowArchitectureBody(answer roles.SpreadAnswer) string {
	return rolestest.Architecture(map[string]any{
		"status":         "done",
		"summary":        nil,
		"instances":      nil,
		"spread_answers": []roles.SpreadAnswer{answer},
	})
}

func architectureCorrection(citations ...roles.SpreadCitation) roles.SpreadAnswer {
	return roles.SpreadAnswer{
		Candidates: citations,
		Decision:   "issue",
		Reason:     "The peers keep making the same choice.",
		Obligation: "Select one parser default.",
		NextEdit:   "Update the default at its owner.",
		Cost:       "The callers keep their dependencies.",
		Correction: &roles.SpreadCorrection{
			Title:          "Unify parser defaults",
			Kind:           "task",
			Change:         "Share the default.",
			Acceptance:     "An empty input works on both routes.",
			Planning:       "direct",
			PlanningReason: "The owner and callers are known.",
		},
	}
}

// The fake harness returns both types of head judgment, then exercises
// refusals against the facts carried by the same runner lease.
func TestRunnerArchitectureSpread(t *testing.T) {
	bin := buildHarnessExecutable(t)
	ctx := &controlplane.ResultContext{
		RequiredSection: "Acceptance",
		Architecture: &roles.ArchitectureContext{
			Candidates: []roles.SpreadEvidence{
				{ID: "parser", Sites: map[string]string{"1": "parse.go", "2": "reader.go"}, Matches: map[int]bool{17: true}},
				{ID: "codec", Sites: map[string]string{"1": "encode.go", "2": "decode.go"}},
			},
		},
	}
	mixedContext := *ctx
	mixedContext.Architecture = ctx.Architecture.Clone()
	mixedContext.Architecture.Duplicates = true
	answer := architectureCorrection(
		roles.SpreadCitation{Candidate: "parser", Evidence: []string{"1", "2"}},
		roles.SpreadCitation{Candidate: "codec", Evidence: []string{"1", "2"}},
	)
	duplicate := map[string]any{
		"what":       "Parse a default",
		"relation":   "duplicate",
		"risk":       "latent",
		"decision":   "consolidate",
		"added":      map[string]any{"path": "flake.lock", "line": 1},
		"existing":   []map[string]any{{"path": "other.go", "line": 1}},
		"divergence": "One site could change alone.",
		"cost":       "One caller moves.",
		"reason":     "Both callers use the same default.",
		"revisit":    "",
	}
	mixed := rolestest.Architecture(map[string]any{"spread_answers": []roles.SpreadAnswer{answer}, "instances": []any{duplicate}})
	leave := answer
	leave.Decision, leave.Reason, leave.Correction = "leave", "This was a one-time rename.", nil
	rename := rolestest.Architecture(map[string]any{"spread_answers": []roles.SpreadAnswer{leave}})
	covered := answer
	number := 17
	covered.CoveredBy, covered.Correction = &number, nil
	unsupported := rolestest.Architecture(map[string]any{"spread_answers": []roles.SpreadAnswer{covered}})
	window := windowArchitectureContext()
	single := architectureCorrection(roles.SpreadCitation{Candidate: "parser", Evidence: []string{"1.1", "1.2"}})
	for _, tc := range []struct {
		name, body string
		context    *controlplane.ResultContext
		outcome    measures.Outcome
	}{
		{"mixed grouped correction", mixed, &mixedContext, measures.OutcomeDone},
		{"unoffered duplicate evidence", mixed, ctx, measures.OutcomeFailed},
		{"one-time rename", rename, ctx, measures.OutcomeDone},
		{"invented key", strings.Replace(mixed, `"candidate":"codec"`, `"candidate":"invented"`, 1), &mixedContext, measures.OutcomeFailed},
		{"omitted candidate", strings.Replace(mixed, `,{"candidate":"codec","evidence":["1","2"]}`, "", 1), &mixedContext, measures.OutcomeFailed},
		{"unsupported coverage", unsupported, ctx, measures.OutcomeFailed},
		{"repeated citation", strings.Replace(mixed, `["1","2"]`, `["1","1"]`, 1), &mixedContext, measures.OutcomeFailed},
		{"single-change window", windowArchitectureBody(single), window, measures.OutcomeFailed},
		{"invalid planning choice", strings.Replace(mixed, `"planning":"direct"`, `"planning":""`, 1), &mixedContext, measures.OutcomeFailed},
		{"spread consolidation", strings.Replace(rename, `"decision":"leave"`, `"decision":"consolidate"`, 1), ctx, measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			var specs []agent.Spec
			harness := specHarness{fake.New(bin, resultScript(t, tc.body)), &specs}
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
			sys.wantRoleWithContext(t, controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}, roles.ArchitectureRole, tc.context)
			syncOnce(t, r)
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			uploadOnce(t, r)
			waitForAttempts(t, r)
			if tc.outcome == measures.OutcomeFailed && len(specs) != 2 {
				t.Fatalf("invalid answer got %d turns, want one repair", len(specs))
			}
			if len(specs) == 0 || specs[0].Web || specs[0].Access != agent.ReadOnly || specs[0].Dirs[0].Access != agent.ReadOnly {
				t.Fatal("architecture harness granted web tools or write access")
			}
			checkStoredReviewResult(t, sys, r, id, tc.body, tc.outcome)
		})
	}
}
