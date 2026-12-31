package apiserver

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/target"
)

func TestEncodeJourneySetup(t *testing.T) {
	lease := controlplane.LeaseGrant{}
	if got := encodeLease(lease).GetJourneySetup(); got != nil {
		t.Fatalf("unset setup encoded as %v", got)
	}
	lease.JourneySetup = &target.UpSetup{Nodes: 3, Config: "one control plane"}
	if got := encodeLease(lease).GetJourneySetup(); got.GetNodes() != 3 || got.GetConfig() != lease.JourneySetup.Config {
		t.Fatalf("encoded setup = %v", got)
	}
}

func TestEncodeLeaseKindFields(t *testing.T) {
	// Give each kind every possible input to catch leaking other kinds' fields
	// as well as losing fields required by its own kind.
	gate := controlplane.LeaseGate{Name: "gate", Command: []string{"gate"}}
	lease := controlplane.LeaseGrant{
		ID:           "attempt",
		Generation:   1,
		WorkItem:     "item",
		Slots:        map[string]int{"build": 1},
		TimeLeft:     time.Minute,
		StartHead:    "head",
		Prepare:      []string{"prepare"},
		Refresh:      []string{"refresh"},
		Timeout:      time.Minute,
		Environment:  target.Environment{Shell: "default"},
		ConfigCommit: "config",
		Role:         "author",
		Profile:      "profile",
		Brief:        "brief",
		Resume:       "session",
		ResumeBrief:  "resume",
		ReviewedHead: "reviewed",
		Fix:          [][]string{{"fix"}},
		Context:      []string{"context"},
		Focused:      []string{"focused"},
		Check:        []string{"check"},
		Flakes:       "flakes",
		Rounds:       1,
		Gates:        []controlplane.LeaseGate{gate},
		Journeys: target.Journeys{
			Build:    []string{"build"},
			Up:       []string{"up"},
			Clean:    []string{"clean"},
			Requires: []string{"libvirt"},
		},
		JourneySetup:  &target.UpSetup{Nodes: 1},
		WorldHold:     time.Minute,
		Files:         map[string][]byte{"report": []byte("report")},
		ResultContext: &controlplane.ResultContext{LaterRound: true},
	}
	lease.Journeys.Timeout.Duration = time.Minute
	common := strings.Fields("kind attempt_id generation work_item slots time_left_millis start_head prepare refresh command_timeout_millis environment config_commit")
	for _, tc := range []struct {
		kind, fields string
		inputs       controlplane.KindInputs
	}{
		{apitransport.KindGate, "run_gate gate_base", controlplane.GateLease{Gate: gate, Base: "base"}},
		{
			apitransport.KindRebase,
			"role rebase_onto rebase_turns check flakes",
			controlplane.RebaseInputs{
				Onto:  "onto",
				Turns: []controlplane.TurnGrant{{Role: "resolver", Profile: "test/m/default"}},
			},
		},
		{apitransport.KindRole, "role profile brief resume_session resume_brief reviewed_head fix context focused check flakes round_limit gates journey_build journey_setup journey_up journey_clean journey_timeout_millis world_hold_millis files result_context journey_requires", controlplane.RoleInputs{}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			grant := lease
			grant.Inputs = tc.inputs
			wire := encodeLease(grant)
			if wire.GetKind() != tc.kind {
				t.Fatalf("kind = %q, want %q", wire.GetKind(), tc.kind)
			}
			var got []string
			wire.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
				got = append(got, string(field.Name()))
				return true
			})
			want := append(slices.Clone(common), strings.Fields(tc.fields)...)
			slices.Sort(want)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("encoded fields = %v, want %v", got, want)
			}
		})
	}
}

func TestDecodeResultKind(t *testing.T) {
	gate := &apiv1.GateResult{Status: "error", Error: "gate failed"}
	rebase := &apiv1.RebaseResult{Status: "pushed", Commit: "commit"}
	for _, kind := range []string{apitransport.KindRole, apitransport.KindGate, apitransport.KindRebase, "", "journey"} {
		t.Run(kind, func(t *testing.T) {
			got := decodeResult(&apiv1.AttemptResult{Kind: kind, Outcome: "failed"})
			if got == nil || got.Outcome != "failed" || got.Gate != nil || got.Rebase != nil {
				t.Fatalf("failed result = %+v", got)
			}
			got = decodeResult(&apiv1.AttemptResult{Kind: kind, Outcome: "done", Gate: gate})
			if kind == apitransport.KindGate {
				if got == nil || got.Gate == nil || got.Gate.Status != gate.Status || got.Gate.Error != gate.Error || got.Rebase != nil {
					t.Fatalf("gate result = %+v", got)
				}
			} else if got != nil {
				t.Fatalf("foreign gate result accepted: %+v", got)
			}
			got = decodeResult(&apiv1.AttemptResult{Kind: kind, Outcome: "done", Rebase: rebase})
			if kind == apitransport.KindRebase {
				if got == nil || got.Rebase == nil || got.Rebase.Status != rebase.Status || got.Rebase.Commit != rebase.Commit || got.Gate != nil {
					t.Fatalf("rebase result = %+v", got)
				}
			} else if got != nil {
				t.Fatalf("foreign rebase result accepted: %+v", got)
			}
		})
	}
	if got := decodeResult(&apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "done", Body: []byte("{}")}); got == nil || string(got.Body) != "{}" {
		t.Fatalf("role result = %+v", got)
	}
}

// Counting only the brief or omitting a reserve admits a lease without room
// for the rest of the reply.
func TestLeaseFits(t *testing.T) {
	lease := controlplane.LeaseGrant{
		Role:      "triager",
		Profile:   "fixture/triage/high",
		Slots:     map[string]int{"agent": 1},
		StartHead: strings.Repeat("a", 40),
		Brief:     strings.Repeat("x", apitransport.MaxMessageSize),
	}
	const limit = apitransport.MaxMessageSize - (4 << 10) - (64 << 10)
	size := func() int {
		return proto.Size(&apiv1.SyncResponse{Granted: []*apiv1.Lease{encodeLease(lease)}})
	}
	atLimit := len(lease.Brief) - (size() - limit)
	for _, delta := range []int{-1, 0, 1} {
		lease.Brief = strings.Repeat("x", atLimit+delta)
		if size() != limit+delta {
			t.Fatalf("test response size = %d, want %d", size(), limit+delta)
		}
		if got, want := LeaseFits(lease), delta <= 0; got != want {
			t.Errorf("LeaseFits at %d bytes = %t, want %t", size(), got, want)
		}
	}
}

func TestWireLeaseKinds(t *testing.T) {
	for _, kind := range controlplane.LeaseKinds() {
		if wireKinds[kind] == "" {
			t.Errorf("no wire kind for %s", kind)
		}
	}
}
