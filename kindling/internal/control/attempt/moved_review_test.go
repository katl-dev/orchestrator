package attempt_test

import (
	"fmt"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// cumulativeUsage runs one session whose reported usage is its total so far: 3
// tokens after the first turn and 5 after the second.
type cumulativeUsage struct{ harness }

func (h *cumulativeUsage) Decode(stream io.Reader, emit func(agent.Event) error) error {
	if _, err := io.ReadAll(stream); err != nil {
		return err
	}
	tokens := int64(1 + 2*h.runs)
	for _, e := range []agent.Event{
		{Kind: agent.EventSession, Session: "s1"},
		{Kind: agent.EventUsage, Usage: agent.Usage{Input: tokens}},
		{Kind: agent.EventResult, Result: []byte(`{}`)},
		{Kind: agent.EventEnd},
	} {
		if err := emit(e); err != nil {
			return fmt.Errorf("emit: %w", err)
		}
	}
	return nil
}

// Rejects charging a resumed turn, such as a repair, as a full run.
func TestResumedTurnIsChargedForWhatItAdds(t *testing.T) {
	f := newFixture(t)
	f.runner.Harnesses = map[string]agent.Harness{"two": &cumulativeUsage{}}
	f.cfg.Models["two/c"] = config.Model{ID: "c", Price: agent.Price{Input: 1e6}}
	f.repo.Fetch()
	run := f.runner.Context(&attempt.Job{Issue: 7, Slotted: true})
	ctx := t.Context()
	work, err := run.Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	rec := started(config.RoleDesigner)

	err = run.WithSlot(ctx, func(slot jobs.Slot) error {
		reply, err := slot.Ask(ctx, work, &rec, jobs.Turn{Text: "go on"})
		if err != nil {
			return err
		}
		_, err = slot.Ask(ctx, work, &rec, jobs.Turn{Text: "repair", Session: reply.Session})
		return err
	})

	want := []ledger.ModelUsage{{Tokens: agent.Usage{Model: "c", Input: 5}, Price: agent.Price{Input: 1e6}}}
	if err != nil || math.Abs(rec.Cost-5) > 1e-9 || !slices.Equal(rec.Usage, want) || rec.CostIncomplete {
		t.Fatalf("rec = %+v, %v; want 5 tokens charged once", rec, err)
	}
}
