package observe

import (
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const (
	deliverSummaryRun   = `jq -e 'all(.[]; .result == "success")' <<<"$NEEDS"`
	deliverSummaryNeeds = `${{ toJSON(needs) }}`
	deliverSummaryStep  = `    steps:
      - env:
          NEEDS: ` + deliverSummaryNeeds + `
        run: ` + deliverSummaryRun + `
`
)

const deliverSummaryWorkflow = `jobs:
  checks:
    name: Checks
  middle:
    needs: checks
  result:
    name: CI
    needs: [middle]
    if: always()
    runs-on: ubuntu-24.04
` + deliverSummaryStep

// classifySummaryFailure classifies a group whose job Checks was interrupted
// and whose job CI failed, under the workflow. An empty workflow is not found.
func classifySummaryFailure(t *testing.T, workflow string) mergeGroupOutcome {
	t.Helper()
	const path, sha = ".github/workflows/ci.yml", "abcdef012345abcdef012345abcdef012345abcd"
	st := &githubtest.State{}
	if workflow != "" {
		st.Workflows = map[string]map[string]string{sha: {path: workflow}}
	}
	_, gh := controltest.NewGitHub(t, st)
	rd := &Reader{GitHub: gh, Log: slog.New(slog.DiscardHandler)}
	got, err := rd.classifyMergeGroup(t.Context(), []github.MergeGroupRun{{
		Path:    path,
		HeadSHA: sha,
		Jobs: []github.Job{
			{ID: 42, Name: "Checks", Status: "completed", Conclusion: "cancelled"},
			{ID: 43, Name: "CI", Status: "completed", Conclusion: "failure"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The recognised form is what excuses the failure, so the other cases differ
// from it. The repository's own workflow is evidence that the form is usable:
// its result job and the recognised command must change together.
func TestSummaryFailureOfInterruptedGroupIsNotReal(t *testing.T) {
	repository, err := os.ReadFile("../../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	for name, workflow := range map[string]string{"recognised": deliverSummaryWorkflow, "repository CI": string(repository)} {
		t.Run(name, func(t *testing.T) {
			if got := classifySummaryFailure(t, workflow); got.realFailure || len(got.interrupted) != 1 || len(got.failed) != 1 {
				t.Errorf("outcome = %+v, want an interruption", got)
			}
		})
	}
}

// A needs path and a summary command cannot excuse steps that also run their
// own validation or run the summary under different conditions.
func TestUnrecognisedSummaryFailureIsReal(t *testing.T) {
	base := deliverSummaryWorkflow
	replaced := func(old, new string) string { return strings.Replace(base, old, new, 1) }
	for _, tt := range []struct {
		name, workflow string
	}{
		{"workflow not found", ""},
		{"invalid workflow", "jobs: ["},
		{"ambiguous name", replaced(deliverSummaryStep, deliverSummaryStep+"  other:\n    name: CI\n")},
		{"expression name", replaced("name: CI", "name: ${{ inputs.summary }}")},
		{"no needs path", replaced("needs: [middle]", "needs: []")},
		{
			"alias names an unrelated job",
			replaced(`  middle:
    needs: checks
  result:
    name: CI
    needs: [middle]
`, `  other: {}
  middle:
    needs: &checks other
  result:
    name: CI
    needs: *checks
`),
		},
		{"uses step", replaced(deliverSummaryStep, "    steps:\n      - uses: actions/checkout@v7\n")},
		{"reusable workflow", replaced("    runs-on: ubuntu-24.04\n"+deliverSummaryStep, "    uses: ./.github/workflows/other.yml\n")},
		{
			"independent shell check",
			replaced(deliverSummaryStep, `    steps:
      - run: |
          git init
          git fetch "${{ github.server_url }}/${{ github.repository }}.git" "$GITHUB_SHA"
          git checkout FETCH_HEAD
          ./scripts/check
`),
		},
		{"second step", replaced(deliverSummaryStep, deliverSummaryStep+"      - run: ./scripts/check\n")},
		{"extra command", replaced(deliverSummaryRun, deliverSummaryRun+"; ./scripts/check")},
		{"checks need outputs", replaced(deliverSummaryRun, `jq -e '.middle.outputs.checked == "true"' <<<"$NEEDS"`)},
		{"step shell", replaced("        run:", "        shell: bash {0}\n        run:")},
		{"workflow default shell", replaced("jobs:", "defaults:\n  run:\n    shell: bash {0}\njobs:")},
		{"job environment", replaced(deliverSummaryStep, "    env: {EXTRA: value}\n"+deliverSummaryStep)},
		{"different needs value", replaced(deliverSummaryNeeds, "'{}'")},
		{"extra step environment", replaced("          NEEDS:", "          EXTRA: value\n          NEEDS:")},
		{"no steps", replaced(deliverSummaryStep, "")},
		{"unreadable steps", replaced(deliverSummaryStep, "    steps: {run: hello}\n")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.workflow == base {
				t.Fatal("the case does not differ from the recognised workflow")
			}
			if got := classifySummaryFailure(t, tt.workflow); !got.realFailure {
				t.Errorf("outcome = %+v, want a real failure", got)
			}
		})
	}
}
