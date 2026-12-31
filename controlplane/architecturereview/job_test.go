package architecturereview

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type coverageAdmission struct{ t *testing.T }

func (a coverageAdmission) ListedMaterial(_ context.Context, open map[int]github.Issue, label string, prs []admission.ListedPR) (map[int]admission.Material, error) {
	a.t.Helper()
	if len(open) != 2 || open[17].Number != 17 || open[18].Number != 18 || label != "ready" || len(prs) != 0 {
		a.t.Fatalf("admission received %+v, %q, %v", open, label, prs)
	}
	return map[int]admission.Material{17: {Admitted: true}, 18: {}}, nil
}

// Rejects using head author preference for a window, sending ineligible issues
// to admission, or offering coverage whose text failed admission. A brief
// naming a missing file, or a file outside the mounted output directory, also fails.
func TestPrepareArchitectureModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	first := agent.Profile{Harness: "fixture", Model: "first", Effort: "medium"}
	second := agent.Profile{Harness: "alternate", Model: "second", Effort: "medium"}
	profiles, err := budget.New(store, &agent.Config{
		Roles:    map[string][]agent.Profile{roles.ArchitectureRole: {first, second}},
		Models:   map[string]string{first.ModelAlias(): "first", second.ModelAlias(): "second"},
		Families: map[string]string{"first": "one", "second": "two"},
	}, nil, budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	author := first.String()
	cfg := target.Config{
		Spread: spread.Defaults(),
		Work:   target.Work{ReadyLabel: "ready"},
		Labels: target.Labels{Exclude: []string{"excluded"}},
	}
	job := controlplane.Job{Grant: controlplane.Grant{WorkItem: "1", StartHead: "pinned"}}
	head, ok, err := Prepare(t.Context(), job, spread.ReviewEvidence{End: "pinned", Head: &spread.Head{Revision: "pinned"}},
		&author, 1, nil, cfg, nil, profiles)
	if err != nil || !ok || head.Profile != second.String() || head.WritesBranch {
		t.Fatalf("head review profile = %q, available %t, err %v", head.Profile, ok, err)
	}
	if strings.Contains(head.Brief, "spread-evidence.json") {
		t.Fatalf("head with no candidates was sent to an evidence file: %s", head.Brief)
	}
	window, ok, err := Prepare(t.Context(), job, spread.ReviewEvidence{
		End: "pinned",
		Window: []spread.WindowReviewCandidate{{
			ID:       "parser",
			Key:      spread.Key{Measure: spread.Hot, Path: "parser.go"},
			Related:  []int{17, 18, 19, 20, 21},
			Evidence: spread.WindowEvidence{Count: 30, Denominator: 100, Threshold: 10},
		}},
	}, &author, 1, []github.Issue{
		{Number: 1, State: "OPEN"},
		{Number: 17, State: "OPEN"},
		{Number: 18, State: "OPEN"},
		{Number: 19, State: "CLOSED"},
		{Number: 20, State: "OPEN", Type: "Epic"},
		{Number: 21, State: "OPEN", Labels: map[string]github.Attribution{"excluded": {}}},
	}, cfg, coverageAdmission{t}, profiles)
	if err != nil || !ok || window.Profile != first.String() || window.WritesBranch {
		t.Fatalf("window review profile = %q, available %t, err %v", window.Profile, ok, err)
	}
	file := window.Files[spread.ReviewEvidenceFile]
	if !strings.Contains(window.Brief, "/out/spread-evidence.json") || !slices.Contains(window.WholeFiles, spread.ReviewEvidenceFile) {
		t.Fatalf("review lacks the path or can truncate its evidence: %+v", window)
	}
	context := window.ResultContext.Architecture
	matches := context.Candidates[0].Matches
	if !context.Window || len(matches) != 1 || !matches[17] ||
		!bytes.Contains(file, []byte(`"Number":17`)) || bytes.Contains(file, []byte(`"Number":18`)) {
		t.Fatalf("window coverage is inconsistent with admission: %s and %v", file, matches)
	}
}
