package architecture

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The architectural review chooses before it opens a checkout or asks anything.
func TestProfileIsChosenFirst(t *testing.T) {
	cfg := func() *config.Config { return &config.Config{} }
	pr := &github.PR{}
	pr.Head.SHA = "head"
	o := issue.Snapshot{PR: pr, Review: &issue.Review{Head: "reviewed"}}

	update, err := New(cfg, nil, nil, judges.New(cfg), nil, nil, nil, nil, nil).Run(t.Context(), nil, o)

	if update != nil || err == nil || err.Error() != "no profile is configured" {
		t.Errorf("update = %v, err = %v, want only the failed choice", update, err)
	}
}
