package observe

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// An unavailable head exposes both an unused size read and a skipped required read.
func TestObserveArchitectureSizeGate(t *testing.T) {
	repo := gitwstest.NewRepo(t)
	repo.Fetch()
	const head = "1111111111111111111111111111111111111111"
	const earlier = "2222222222222222222222222222222222222222"
	pr := githubtest.OpenPR(head, true)
	for _, tt := range []struct {
		name       string
		rerunLines int
		judgedPR   int
		judgedHead string
		wantErr    bool
	}{
		{"gate disabled", 0, pr.Number, earlier, false},
		{"judged on this head", 700, pr.Number, head, false},
		{"judged on another PR", 700, pr.Number + 1, earlier, false},
		{"gate applies", 700, pr.Number, earlier, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Architecture: config.Architecture{RerunLines: tt.rerunLines}}
			reader := &Reader{
				Config:     func() *config.Config { return cfg },
				Git:        repo.WS,
				DefaultRef: func() string { return "origin/main" },
			}
			judged := ledger.Attempt{Role: config.RoleArchitecture, PR: tt.judgedPR, Head: tt.judgedHead, Outcome: ledger.OutcomeStructured}
			o := Observation{
				Facts: decide.Facts{
					Snapshot: issue.Snapshot{
						Issue:  decidetest.OpenIssue(),
						PR:     pr,
						Ledger: ledger.Ledger{Attempts: []ledger.Attempt{judged}},
					},
				},
			}
			err := reader.ReadArchitecture(t.Context(), &o, issue.PullRequestRecords{})
			if (err != nil) != tt.wantErr {
				t.Errorf("observeArchitecture error = %v, want error: %t", err, tt.wantErr)
			}
		})
	}
}
