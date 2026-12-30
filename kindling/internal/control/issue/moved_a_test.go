package issue_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func movedANamed(d issue.Draft, key, title string) issue.Draft {
	d.Key, d.Title = key, title
	return d
}

// Wrong implementations: the union of every attempt's drafts, a fixer that
// replaces the set, and indexes that are not shifted past what precedes them.
func TestOnlyTheFollowUpsInForceAreFiled(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 5, h, 0, 0, 0, time.UTC) }
	impl := func(h int, head string) ledger.Attempt {
		return decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithStarted(at(h)))
	}
	fix := func(h int, head string) ledger.Attempt {
		return decidetest.DoneRow(config.RoleFixer, decidetest.WithHead(head), decidetest.WithStarted(at(h)))
	}
	a, b, c, d := movedANamed(filingtest.LeaseDraft(), "a", "A"), movedANamed(filingtest.TableDraft(), "b", "B"), movedANamed(filingtest.BudgetDraft(), "c", "C"), movedANamed(filingtest.LeaseDraft(), "d", "D")
	d.After = []int{1}
	b.After = []int{1}

	tests := []struct {
		name     string
		attempts []ledger.Attempt
		posted   map[int][]issue.Draft // by the hour the attempt started
		want     []string              // key and after, per draft
	}{
		{"a later implementer replaces the set", []ledger.Attempt{impl(9, "h0"), impl(10, "h1")}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"c[]"}},
		{"a later implementer without a comment leaves nothing", []ledger.Attempt{impl(9, "h0"), impl(10, "h1")}, map[int][]issue.Draft{9: {a}}, nil},
		{"an implementer without a head is not in force", []ledger.Attempt{impl(9, "h0"), decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeChecksFailed, decidetest.WithStarted(at(10)))}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"a[]"}},
		{"a fixer adds to the set and its indexes are shifted", []ledger.Attempt{impl(9, "h0"), fix(10, "h1")}, map[int][]issue.Draft{9: {a, b}, 10: {c, d}}, []string{"a[]", "b[1]", "c[]", "d[3]"}},
		{"a fixer without a head is not filed", []ledger.Attempt{impl(9, "h0"), fix(10, "")}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"a[]"}},
		{"a fixer before the implementer is dropped with the set it joined", []ledger.Attempt{fix(9, "h0"), impl(10, "h1")}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"c[]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := issue.Document{Ledger: ledger.Ledger{Attempts: tt.attempts}}
			for h, drafts := range tt.posted {
				doc.Drafts = append(doc.Drafts, issue.DisplayRecord[issue.AttemptDrafts]{Value: issue.AttemptDrafts{Started: at(h), Drafts: drafts}})
			}

			got := doc.FollowUpsInForce()

			var keys []string
			for _, d := range got {
				after, _ := json.Marshal(append([]int{}, d.After...))
				keys = append(keys, d.Key+string(after))
			}
			if !slices.Equal(keys, tt.want) {
				t.Errorf("follow-ups in force %q, want %q", keys, tt.want)
			}
		})
	}
}
