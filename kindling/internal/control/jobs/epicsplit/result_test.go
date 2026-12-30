package epicsplit

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject applying a grouping to whatever request is active when it arrives. The
// request it answers may have been archived, and another staged, while the
// Designer ran.
func TestEpicGroupingAnswersOnlyItsRequest(t *testing.T) {
	asked := issue.EpicSplit{Source: 1, Batch: "batch", Key: "key", Epic: 2}
	for _, tc := range []struct {
		name   string
		active *issue.EpicSplit
		want   string
	}{
		{name: "same", active: &issue.EpicSplit{Source: 1, Batch: "batch", Key: "key"}, want: "Epic grouping refused: no groups"},
		{name: "archived"},
		{name: "another source", active: &issue.EpicSplit{Source: 3, Batch: "batch", Key: "key"}},
		{name: "another batch", active: &issue.EpicSplit{Source: 1, Batch: "later", Key: "key"}},
		{name: "another draft", active: &issue.EpicSplit{Source: 1, Batch: "batch", Key: "later"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := issue.Document{EpicSplit: tc.active}
			rec := ledger.Attempt{Role: config.RoleDesigner, Started: time.Now(), Outcome: ledger.OutcomeFailed, Detail: "no groups"}
			if err := (groupedEpic{request: asked, rec: rec}).Apply(7, &d); err != nil {
				t.Fatal(err)
			}
			got := ""
			if d.EpicSplit != nil {
				got = d.EpicSplit.Failure
			}
			if got != tc.want || len(d.Ledger.Attempts) != 1 {
				t.Errorf("failure = %q, want %q; attempts = %+v", got, tc.want, d.Ledger.Attempts)
			}
		})
	}
}
