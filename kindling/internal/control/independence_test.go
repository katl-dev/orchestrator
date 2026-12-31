package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// independenceConfig declares families that do not follow harness boundaries.
func independenceConfig() (map[string]config.Model, map[string]config.RoleSpec) {
	models := map[string]config.Model{
		"one/a": {Family: "x"},
		"one/b": {Family: "y"},
		"two/c": {Family: "x"},
		"two/d": {Family: "y"},
	}
	judges := config.RoleSpec{Profiles: []string{"one/a/low", "one/b/low"}}
	return models, map[string]config.RoleSpec{
		config.RoleReviewer:      judges,
		config.RoleRiskyReviewer: {Profiles: []string{"two/c/low", "two/d/low"}},
		config.RoleRechecker:     judges,
		config.RoleChecker:       {Profiles: []string{"two/c/low", "two/d/low"}},
	}
}

// deliveryHarness runs deterministic edits instead of calling a model.
type deliveryHarness map[string]string

func (deliveryHarness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	out, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	result := json.RawMessage("{\"status\":\"done\",\"commit_subject\":\"Revise the change\"}")
	switch string(out) {
	case "done\n":
	case "done-template\n":
		result = json.RawMessage(mustTemplated(author.ImplementerResult{Status: ledger.OutcomeDone, Summary: "Revised it.", CommitSubject: "Revise the change"}))
	default:
		return fmt.Errorf("fake attempt did not finish: %q", out)
	}
	if err := emit(agent.Event{Kind: agent.EventResult, Result: result}); err != nil {
		return err
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

func (deliveryHarness) Name() string                     { return "two" }
func (deliveryHarness) Capabilities() agent.Capabilities { return agent.Capabilities{} }

func (h deliveryHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	script, ok := h[spec.Profile.Model]
	if !ok {
		return agent.Launch{}, fmt.Errorf("no fake attempt for %s", spec.Profile)
	}
	// The implementer's result has the template's shape, every other role's the
	// drafting schema's.
	done := "done"
	if bytes.Contains(spec.ResultSchema, []byte(`"follow_ups"`)) {
		done = "done-template"
	}
	return agent.Launch{Argv: []string{"bash", "-ec", script + "\nprintf '" + done + "\\n'"}}, nil
}

// Keep delivery on the real Git and ledger paths. The subprocess stubs give
// its commands the check shell's tools without evaluating Nix or needing
// namespaces.
func (f *fixture) fakeDelivery(h agent.Harness) {
	f.t.Helper()
	f.useHarnesses(map[string]agent.Harness{h.Name(): h})
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Commands.Check = []string{"bash", "-ec", ":"}
	f.repo.Commit("main", map[string]string{"flake.lock": "{\"version\":7}\n"}, "fixture lock")

	if err := os.WriteFile(f.ca, []byte("fixture trust roots\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// A judge whose role has no profile fails as a job: the pass succeeds, so the
// issue's failed reconciles are not counted, no attempt is recorded, and the
// next resync starts it again. Reject choosing the profile in the pass, and
// asking a finder before knowing what will check it.
func TestJudgeWithoutAProfileFailsItsJob(t *testing.T) {
	for _, role := range []string{config.RoleReviewer, config.RoleChecker} {
		t.Run(role, func(t *testing.T) {
			h := &scriptedReviewer{}
			f, _ := reviewFixture(t, h, false, "")
			onlyProfile(f.s, config.RoleReviewer, "two/c/low")
			onlyProfile(f.s, config.RoleChecker, "two/c/low")
			delete(f.s.config().Roles, role)
			f.s.setSlots(1)
			var logs strings.Builder
			f.logs.capture(&logs, slog.LevelError)
			before := f.outcomes()

			for range 2 {
				f.s.revisit.Forget(7)
				f.must()
				f.s.inflight.Wait()
			}

			if got := strings.Count(logs.String(), `msg="job failed" issue=7 job=review err="no profile is configured"`); got != 2 {
				t.Errorf("failed review jobs = %d, logs %s", got, &logs)
			}
			// A first retry is the short one, so none was counted before it.
			next, retry := f.s.revisit.Failed(7, errors.New("probe"))
			if !retry || next > 10*time.Second || f.outcomes() != before || len(h.specs) != 0 {
				t.Errorf("next retry = %v %t, ledger = %q (was %q), agents asked = %d", next, retry, f.outcomes(), before, len(h.specs))
			}
		})
	}
}
