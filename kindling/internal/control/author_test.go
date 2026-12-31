package control

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject continuing a job recorded before its inputs were kept by key, which
// would run its agent without a brief and push against no commit, and reject
// dropping or repeating what it had spent.
func TestOlderSuspendedAuthorJobIsSettled(t *testing.T) {
	for kind, record := range map[string]string{
		"implement": `{"kind":"implement","brief":"original","files":{"a":"b"},"starting_tree":"t","design_fix":{"brief":"x","report":"y"}`,
		"rebase":    `{"kind":"rebase","brief":"original","conflicted":["a"],"rebase":{"clean":false,"escalated":true}`,
	} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.repo.Fetch()
			work, err := f.s.ws.Checkout(t.Context(), 7, "origin/main")
			if err != nil {
				t.Fatal(err)
			}
			head, err := f.s.ws.Head(t.Context(), work)
			if err != nil {
				t.Fatal(err)
			}
			var old issue.SuspendedJob
			record += `,"work":` + marshal(t, work) + `,"head":"` + head + `","expected":"` + head + `","attempts":[]}`
			if err := json.Unmarshal([]byte(record), &old); err != nil {
				t.Fatal(err)
			}
			old.Attempts = []issue.SuspendedAttempt{{Attempt: decidetest.AttemptRow(config.RoleImplementer, decidetest.WithStarted(time.Now()), decidetest.WithCost(3))}}
			f.seed(func(d *issue.Document) { d.Suspended = &old })
			j := &attempt.Job{Issue: 7, Kind: old.Kind, Suspension: issue.SuspendedJob{Kind: old.Kind, Expected: head}}

			for range 2 {
				if err := f.s.restoreSuspended(t.Context(), j, &old); err != nil {
					t.Fatal(err)
				}
			}

			if _, resumed := j.ResumedWork(); resumed {
				t.Errorf("%s was resumed", old.Kind)
			}
			doc := f.document()
			if doc.Suspended != nil || len(doc.Ledger.Attempts) != 1 || doc.RecordedSpend() != 3 ||
				!doc.Ledger.Attempts[0].OperatorStopped() {
				t.Errorf("%s settled as %+v", old.Kind, doc)
			}
		})
	}
}

// Reject taking a job that was suspended before its delivery began, such as an
// escalated rebase waiting for a slot, as one that left the delivery its inputs.
func TestDeliveryNotYetBegunStartsFromItsInputs(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	h := &scriptedReviewer{results: []string{replanDelivery}, scripts: []string{"printf done > delivery.txt"}}
	f.fakeDelivery(h)
	f.repo.Fetch()
	work, err := f.s.ws.Checkout(t.Context(), 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	j := jobOf(o)
	j.Adopt(&issue.SuspendedJob{Work: work, State: map[string]json.RawMessage{"rebase": []byte(`{"escalated":true}`)}})

	err = runDelivery(f.s, t.Context(), j, o, work, author.Delivery{Profile: "two/c/low", Brief: "resolve the conflict"})
	if err != nil {
		t.Fatal(err)
	}

	if len(h.specs) != 1 || !strings.HasPrefix(h.specs[0].Brief, "resolve the conflict") {
		t.Fatalf("launches = %+v, want the delivery's own brief", h.specs)
	}
}

// Reject giving the handover turn the attempt's time, which lets a session that
// has already failed hold its slot far longer than a handover may take.
func TestHandoverTurnHasItsOwnTimeLimit(t *testing.T) {
	late := mustTemplated(author.ImplementerResult{
		Status: ledger.OutcomeStopped,
		Need: ledger.Need{
			Kind:    ledger.NeedHandover,
			Summary: "The check keeps failing",
			What:    "Tried the repair",
			Why:     "The failure persists",
			State:   "The check reports the same problem",
			Suggest: "retry",
		},
	})
	f, h := switchAuthorFixture(t, []string{replanDelivery, late}, "", "sleep 5")
	f.s.config().Limits.Rounds = 1
	f.s.config().Limits.HandoverTimeout.Duration = 200 * time.Millisecond
	f.s.config().Commands.Check = []string{"bash", "-ec", "exit 1"}

	f.replanStep(decide.ActImplement)

	got := f.document().Ledger.Last()
	if len(h.specs) != 2 || got == nil || got.Need == nil || !got.Need.Built {
		t.Fatalf("attempt = %+v after %d launches, want kindling's own handover", got, len(h.specs))
	}
}
