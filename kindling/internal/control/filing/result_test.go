package filing

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/roles"
)

// resultFiler reads only its limits: none of these drafts names an issue.
func resultFiler(limit int) *Filer {
	cfg := &config.Config{Limits: config.Limits{FiledDrafts: limit}}
	return &Filer{config: func() *config.Config { return cfg }}
}

func resultDraft(key, title string) issue.Draft {
	return issue.Draft{Key: key, Title: title, Kind: issue.DraftTask, Body: "Do it.\n\n**Done when:** it is done.\n"}
}

// Wrong implementation: validating a fixer's drafts without the set they join,
// which would be refused only at merge.
func TestFixerMayNotReuseAKeyInForce(t *testing.T) {
	f := resultFiler(3)
	kept := []issue.Draft{resultDraft("lease-parser", "Parse the lease file")}

	report, err := f.CheckResultDrafts(context.Background(), 7, config.RoleFixer, []issue.Draft{resultDraft("lease-parser", "Render")}, 3, kept)
	if err != nil || !strings.Contains(report, "lease-parser") {
		t.Errorf("reused key: report %q, err %v; want one naming the key", report, err)
	}
	if report, err := f.CheckResultDrafts(context.Background(), 7, config.RoleFixer, []issue.Draft{resultDraft("status-table", "Render the status table")}, 3, kept); report != "" || err != nil {
		t.Errorf("fresh key: report %q, err %v", report, err)
	}
}

// Wrong implementations: counting only a fixer's own drafts against the cap,
// which lets the set in force outgrow what an implementer may return whole, and
// counting the set in force against an implementer's replacement of it.
func TestFixerMayNotTakeTheSetInForceOverTheCap(t *testing.T) {
	f := resultFiler(3)
	ctx := context.Background()
	kept := []issue.Draft{resultDraft("lease-parser", "Parse the lease file"), resultDraft("second", "Second"), resultDraft("third", "Third")}
	extra := resultDraft("fourth", "Fourth")

	report, err := f.CheckResultDrafts(ctx, 7, config.RoleFixer, []issue.Draft{extra}, 3, kept)
	if err != nil || !strings.Contains(report, "the limit is 3") {
		t.Errorf("fixer over the cap: report %q, err %v; want a refusal naming the limit", report, err)
	}
	if report, err := f.CheckResultDrafts(ctx, 7, config.RoleFixer, []issue.Draft{extra}, 3, kept[:2]); report != "" || err != nil {
		t.Errorf("fixer reaching the cap: report %q, err %v; want it accepted", report, err)
	}
	// An implementer returns the whole set in force, which the fixer's cap keeps within the limit.
	whole := append(slices.Clone(kept[:2]), extra)
	if report, err := f.CheckResultDrafts(ctx, 7, config.RoleImplementer, whole, 3, nil); report != "" || err != nil {
		t.Errorf("implementer returning the set in force: report %q, err %v; want it accepted", report, err)
	}
}

// A set is refused when the comment that records it would not fit.
func TestDraftsMustFitTheCommentThatKeepsThem(t *testing.T) {
	f := resultFiler(20)
	long := resultDraft("lease-parser", "Parse the lease file")
	long.Body = strings.Repeat("x", 70000) + "\n\n**Done when:** it fits.\n"

	report, err := f.CheckResultDrafts(context.Background(), 7, config.RoleDesigner, []issue.Draft{long}, 20, nil)
	if err != nil || !strings.Contains(report, "65536") || !strings.Contains(report, "bodies or workflows") {
		t.Errorf("report %q, err %v; want one naming 65536 and bodies or workflows", report, err)
	}

	// Reject excluding workflows from the recorded size or the refusal.
	var drafts []issue.Draft
	for i := 1; i <= 5; i++ {
		d := resultDraft(fmt.Sprintf("lease-parser-%d", i), fmt.Sprintf("Parse lease file %d", i))
		d.Workflow = &roles.OperatorWorkflow{
			Start:    "A lease file on disk.",
			Commands: "echo " + strings.Repeat("x", 15000),
			Progress: "The command prints its output.",
			Errors:   "Rerun if interrupted.",
			End:      "The command has completed.",
		}
		drafts = append(drafts, d)
	}
	report, err = f.CheckResultDrafts(context.Background(), 7, config.RoleDesigner, drafts, 20, nil)
	if err != nil || !strings.Contains(report, "65536") || !strings.Contains(report, "bodies or workflows") {
		t.Errorf("workflow report %q, err %v; want one naming 65536 and bodies or workflows", report, err)
	}

	if report, err := f.CheckResultDrafts(context.Background(), 7, config.RoleDesigner, []issue.Draft{resultDraft("lease-parser", "Parse the lease file")}, 20, nil); report != "" || err != nil {
		t.Errorf("fileable drafts: report %q, err %v", report, err)
	}
}
