package author_test

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Object existence alone must not accept a side-branch commit, and invalid
// path syntax must be refused before Git looks up the argument.
func TestUncheckedMetIsRecorded(t *testing.T) {
	ctx := context.Background()
	repo := gitwstest.NewRepo(t)
	side := repo.Commit("side", map[string]string{"side.txt": "side only\n"}, "side branch")
	repo.Fetch()
	work, err := repo.WS.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	checker := &author.MetChecker{Base: func() string { return "origin/main" }, Git: repo.WS}
	for _, tc := range []struct {
		name   string
		refs   []string
		reason string
	}{
		{name: "side branch commit", refs: []string{side}, reason: "could not verify commit"},
		{name: "unknown commit", refs: []string{strings.Repeat("0", 40)}, reason: "could not verify commit"},
		{name: "missing path", refs: []string{"a.txt", "side.txt"}, reason: "could not verify path"},
		{name: "empty list", reason: "1 to 10 references"},
		{name: "parent traversal", refs: []string{"../etc/passwd"}, reason: "invalid reference"},
		{name: "nested parent traversal", refs: []string{"sub/../a.txt"}, reason: "invalid reference"},
		{name: "option", refs: []string{"--upload-pack=x"}, reason: "invalid reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := author.MetClaim{Account: "The code covers the criterion.", Refs: tc.refs}
			rec := decidetest.AttemptRow(config.RolePlanner)
			if err := checker.Check(ctx, work, claim, &rec); err != nil {
				t.Fatal(err)
			}
			if rec.Outcome != ledger.OutcomeMetUnchecked || rec.Met == nil || !strings.Contains(rec.Met.Unchecked, tc.reason) {
				t.Fatalf("attempt = %+v, evidence = %+v, want unchecked for %q", rec, rec.Met, tc.reason)
			}
		})
	}
}

// Wrong implementations: a later designer attempt that is not shown the drafts
// its result replaces, which drops them, or one that shows them on every issue.
func TestDesignFixBriefCarriesDraftsInForce(t *testing.T) {
	a, _ := briefs(t)
	a.Consolidation = movedANoConsolidation{}
	lease, table := filingtest.LeaseDraft(), filingtest.TableDraft()
	design := issue.Snapshot{
		Author: config.RoleDesigner,
		Issue:  decidetest.OpenIssue(),
		PR:     githubtest.OpenPR("h1", false),
		Drafts: &issue.AttemptDrafts{Drafts: []issue.Draft{lease, table}},
	}
	fix := &issue.Fix{Head: "h1", Asked: true}

	brief, err := a.ImplementBrief(context.Background(), design, fix)
	if err != nil {
		t.Fatal(err)
	}
	requireHas(t, brief, "## Drafts in force", `"key": "lease-parser"`, `"key": "status-table"`, "replace these whole")

	ordinary := issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", false)}
	if brief, err := a.ImplementBrief(context.Background(), ordinary, fix); err != nil || strings.Contains(brief, "Drafts in force") {
		t.Errorf("implementer brief: err %v, drafts section %v", err, strings.Contains(brief, "Drafts in force"))
	}
}

type movedANoConsolidation struct{}

func (movedANoConsolidation) WriteOptional(context.Context, *brief.Brief, issue.Snapshot) error {
	return nil
}
