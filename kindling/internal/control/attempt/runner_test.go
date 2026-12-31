package attempt

import (
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

type observationStream struct {
	agent.Harness
	tools *agent.ToolObservations
}

func (s observationStream) Decode(_ io.Reader, emit func(agent.Event) error) error {
	if s.tools != nil {
		if err := emit(agent.Event{Kind: agent.EventTools, Tools: s.tools}); err != nil {
			return err
		}
	}
	if err := emit(agent.Event{Kind: agent.EventResult, Result: json.RawMessage(`{"done":true}`)}); err != nil {
		return err
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

// Reject dropping the reduction at the shared turn boundary or replacing an
// absent observation with a known zero.
func TestDecodeRunCarriesToolObservations(t *testing.T) {
	for _, tools := range []*agent.ToolObservations{nil, {Calls: 2}, {Calls: 0, ReadPaths: []string{}}} {
		run, completed, _, err := decodeRun(observationStream{tools: tools}, strings.NewReader(""), "model", "", nil, nil, nil, nil)
		if err != nil || !completed || string(run.Result) != `{"done":true}` || !reflect.DeepEqual(run.Tools, tools) {
			t.Errorf("run = %+v, tools = %+v, completed = %v, error = %v, want tools %+v and a completed run", run, run.Tools, completed, err, tools)
		}
	}
}

// Pricing must subtract only the matching baseline, honor a model's own
// configured rate (even zero), and identify when the profile rate was used.
func TestPriceRecordsModelDeltasAndAppliedRates(t *testing.T) {
	primary := agent.Price{Input: 1e6, CacheRead: 2e6, CacheWrite: 3e6, Output: 4e6}
	secondary := agent.Price{Input: 5e6, CacheRead: 6e6, CacheWrite: 7e6, Output: 8e6}
	cfg := config.Config{Models: map[string]config.Model{
		"one/a": {ID: "primary", Price: primary},
		"one/b": {ID: "secondary", Price: secondary},
		"one/c": {ID: "free"},
	}}
	reported := map[string]agent.Usage{
		"primary":   {Model: "primary", Input: 14, CacheRead: 26, CacheWrite: 38, Output: 50},
		"secondary": {Model: "secondary", Input: 1, CacheRead: 2, CacheWrite: 3, Output: 4},
		"unknown":   {Model: "unknown", Input: 2, CacheRead: 3, CacheWrite: 4, Output: 5},
		"free":      {Model: "free", Input: 9},
	}
	baseline := map[string]agent.Usage{
		"primary": {Model: "primary", Input: 10, CacheRead: 20, CacheWrite: 30, Output: 40},
		"absent":  {Model: "absent", Input: 100},
	}

	usage, cost, other := price(reported, baseline, "primary", cfg.Price, slog.Default())
	want := []ledger.ModelUsage{
		{Tokens: agent.Usage{Model: "free", Input: 9}},
		{Tokens: agent.Usage{Model: "primary", Input: 4, CacheRead: 6, CacheWrite: 8, Output: 10}, Price: primary},
		{Tokens: agent.Usage{Model: "secondary", Input: 1, CacheRead: 2, CacheWrite: 3, Output: 4}, Price: secondary},
		{Tokens: agent.Usage{Model: "unknown", Input: 2, CacheRead: 3, CacheWrite: 4, Output: 5}, Price: primary, FallbackModel: "primary"},
	}
	if !slices.Equal(usage, want) || cost != 190 || !slices.Equal(other, []string{"free", "secondary", "unknown"}) {
		t.Fatalf("usage = %+v, cost = %v, other models = %v, want usage %+v, cost 190 and three other models", usage, cost, other, want)
	}
	body := issue.RenderLedger(ledger.Ledger{Attempts: []ledger.Attempt{{Usage: usage, Cost: cost}}})
	if !strings.Contains(body, "| Tokens (input / cached input / cache write / output) | Cost |") ||
		!strings.Contains(body, "| 16 / 11 / 15 / 19 | $190.00 |") {
		t.Errorf("ledger missing totals in token-kind order:\n%s", body)
	}
}

// Reject mounting the reference repositories for a judging role, which reads
// the repository under review and its brief.
func TestOnlyPlanningRolesReadReferences(t *testing.T) {
	for _, role := range []string{config.RolePlanner, config.RoleDesigner} {
		if !readsReferences(role) {
			t.Errorf("%s does not read references", role)
		}
	}
	for _, role := range []string{config.RoleImplementer, config.RoleReviewer, config.RoleScout, config.RoleTriager} {
		if readsReferences(role) {
			t.Errorf("%s reads references", role)
		}
	}
}
