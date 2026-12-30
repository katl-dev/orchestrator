package control

import (
	"io"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

type sessionlessHarness struct{ *scriptedReviewer }

func (h sessionlessHarness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	return h.scriptedReviewer.Decode(stream, func(e agent.Event) error {
		if e.Kind == agent.EventSession {
			return nil
		}
		return emit(e)
	})
}

// Reject losing the session of a resumed turn whose harness does not name it
// again, which starts the next turn without what the agent knows.
func TestReplyKeepsTheResumedSession(t *testing.T) {
	f := newFiling(t, "kind/design")
	f.s.setSlots(1)
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "c"}}
	f.fakeDelivery(sessionlessHarness{&scriptedReviewer{results: []string{`{"status":"done"}`}}})
	f.initStore()
	j := &attempt.Job{Issue: 7, Slotted: true}
	run := f.s.attempts.Context(j)
	ctx := t.Context()
	work, err := run.Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}

	var reply jobs.Reply
	err = run.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		rec := attemptRow(config.RoleDesigner, withProfile(interruptedProfile), withStarted(time.Now()))
		reply, err = slot.Ask(ctx, work, &rec, jobs.Turn{Text: "go on", Session: "s0"})
		return err
	})

	if err != nil || reply.Session != "s0" {
		t.Fatalf("reply = %+v, %v; want the resumed session", reply, err)
	}
}

// Reject a reload that fails to load replacing the shell the agent has been
// working in with the base's, which drops the tools it declared earlier.
func TestBrokenReloadKeepsTheShell(t *testing.T) {
	f := newFixture(t)
	f.fakeDelivery(deliveryHarness{})
	ctx := t.Context()
	work, err := f.s.attempts.Context(&attempt.Job{Issue: 7}).Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	setting := func() string { return work.(*attempt.Tree).Env().Vars["SHELL_SETTING"] }
	write(t, "updated-shell")(work.Dir())
	if report, err := work.Shell(ctx, true); report != "" || err != nil || setting() != "new" {
		t.Fatalf("load the updated shell: %q %s %v", setting(), report, err)
	}
	write(t, "broken-shell")(work.Dir())

	report, err := work.Shell(ctx, true)

	if report == "" || err != nil || setting() != "new" {
		t.Errorf("setting = %q after report %q, err %v; want the updated shell kept with a report", setting(), report, err)
	}
}
