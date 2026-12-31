package controlplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// LeaseKind identifies the work a runner performs for a lease.
type LeaseKind string

const (
	KindRole   LeaseKind = "role"
	KindGate   LeaseKind = "gate"
	KindRebase LeaseKind = "rebase"
	KindSpread LeaseKind = "spread"
)

// RebaseRole identifies a branch-writing lease that may include model turns.
const RebaseRole = "rebase"

// KindInputs carries the inputs specific to one lease kind.
type KindInputs interface {
	leaseKind() LeaseKind
}

// RoleInputs identifies a lease that runs a role.
type RoleInputs struct {
	Architecture           *roles.ArchitectureContext `json:"architecture,omitempty"`
	RequiredSection        string                     `json:"required_section,omitempty"`
	ArchitectureComparison string                     `json:"architecture_comparison,omitempty"`
}

// RebaseInputs identifies the new base and the model turns the lease may run.
type RebaseInputs struct {
	Onto  string      `json:"onto"`
	Turns []TurnGrant `json:"turns,omitempty"`
}

// TurnGrant fixes a rebase turn's profile and rates.
type TurnGrant struct {
	Role    string                 `json:"role"`
	Profile string                 `json:"profile"`
	Rates   map[string]agent.Price `json:"rates"`
}

// GateWant binds a gate demand to the configuration and base used for its path decision.
type GateWant struct {
	Name, ConfigCommit, Base string
}

// GateLease is the gate's dispatch data, resolved from the target configuration.
type GateLease struct {
	Gate LeaseGate
	Base string
}

func (RoleInputs) leaseKind() LeaseKind   { return KindRole }
func (RebaseInputs) leaseKind() LeaseKind { return KindRebase }
func (GateWant) leaseKind() LeaseKind     { return KindGate }
func (*GateRun) leaseKind() LeaseKind     { return KindGate }
func (GateLease) leaseKind() LeaseKind    { return KindGate }

// The zero input value denotes a role lease.
func kindOf(inputs KindInputs) LeaseKind {
	if inputs == nil {
		return KindRole
	}
	return inputs.leaseKind()
}

// LeaseInputs encodes a stored attempt's kind and its corresponding inputs.
type LeaseInputs struct {
	KindInputs KindInputs
}

func (i LeaseInputs) MarshalJSON() ([]byte, error) {
	value := i.KindInputs
	if value == nil {
		value = RoleInputs{}
	}
	return json.Marshal(struct {
		Kind  LeaseKind  `json:"kind"`
		Value KindInputs `json:"value"`
	}{kindOf(value), value})
}

func (i *LeaseInputs) UnmarshalJSON(data []byte) error {
	var envelope struct {
		Kind  LeaseKind       `json:"kind"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	def, ok := leaseKinds[envelope.Kind]
	if !ok {
		return fmt.Errorf("unknown lease kind %q", envelope.Kind)
	}
	value, err := def.decode(envelope.Value)
	if err != nil {
		return err
	}
	i.KindInputs = value
	return nil
}

func (g Grant) Kind() LeaseKind { return kindOf(g.Inputs.KindInputs) }
func (g Grant) Gate() (*GateRun, bool) {
	gate, ok := g.Inputs.KindInputs.(*GateRun)
	return gate, ok && gate != nil
}

func (g Grant) Rebase() (RebaseInputs, bool) {
	rebase, ok := g.Inputs.KindInputs.(RebaseInputs)
	return rebase, ok
}
func (g LeaseGrant) Kind() LeaseKind { return kindOf(g.Inputs) }

// legacyInputs interprets records written before the kind was explicit.
func legacyInputs(gate *GateRun, onto, role string) KindInputs {
	if gate != nil {
		return gate
	}
	if role == RebaseRole {
		return RebaseInputs{Onto: onto}
	}
	return RoleInputs{}
}

type kindDef struct {
	want            func(*Leases, *Job) (bool, error)
	validate        func(Grant) error
	resolve         func(*Leases, *Job, target.Config, string, SyncReport) (skip, drop bool)
	lease           func(*Leases, *LeaseGrant, Job, target.Config, bool)
	accept          func(*AttemptRecord, AttemptResult)
	validateResult  func(Grant, AttemptResult) bool
	settlesOnReport bool
	mirrorOnly      bool
	measured        bool
	decode          func(json.RawMessage) (KindInputs, error)
}

var leaseKinds map[LeaseKind]kindDef

// LeaseKinds lists the kinds for which the control plane defines a complete lifecycle.
func LeaseKinds() []LeaseKind {
	return slices.Sorted(maps.Keys(leaseKinds))
}

func init() {
	leaseKinds = map[LeaseKind]kindDef{
		KindSpread: spreadLeaseKind(),
		KindRole: {
			want: func(_ *Leases, job *Job) (bool, error) {
				if job.Role == roles.ArchitectureRole {
					if job.ResultContext == nil {
						return false, errors.New("architecture review requires a result context")
					}
					context := *job.ResultContext
					context.Architecture = context.Architecture.Clone()
					job.ResultContext = &context
					inputs, _ := job.Inputs.KindInputs.(RoleInputs)
					inputs.Architecture, inputs.RequiredSection = context.Architecture, context.RequiredSection
					job.Inputs = LeaseInputs{inputs}
				}
				return true, validateGrant(job.Grant)
			},
			validate: func(g Grant) error {
				if g.Role == RebaseRole {
					return errors.New("attempt grant requires an onto commit exactly for a rebase")
				}
				if g.Role == "" {
					return errors.New("attempt grant requires a WorkItem and a role or gate")
				}
				if g.Role == roles.ArchitectureRole {
					if g.WritesBranch || g.StartHead == "" {
						return errors.New("architecture review requires a pinned read-only checkout")
					}
					inputs, _ := g.Inputs.KindInputs.(RoleInputs)
					return inputs.Architecture.Validate()
				}
				return nil
			},
			resolve: func(_ *Leases, job *Job, cfg target.Config, _ string, _ SyncReport) (bool, bool) {
				if isJourneyRunner(*job) {
					job.Labels = append(slices.Clone(job.Labels), cfg.Journeys.Requires...)
				}
				return false, false
			},
			lease:    roleLease,
			accept:   func(*AttemptRecord, AttemptResult) {},
			measured: true,
			decode:   decodeInputs[RoleInputs],
		},
		KindGate: {
			want: wantGate,
			validate: func(g Grant) error {
				if g.ReviewedHead != "" {
					return errors.New("a mechanical grant cannot carry a reviewed head")
				}
				if _, ok := g.Gate(); !ok {
					return errors.New("attempt grant requires a resolved gate")
				}
				if g.Role == RebaseRole {
					return errors.New("attempt grant requires an onto commit exactly for a rebase")
				}
				return nil
			},
			resolve: resolveGateJob,
			lease: func(_ *Leases, lease *LeaseGrant, job Job, _ target.Config, _ bool) {
				gate, _ := job.Gate()
				lease.Inputs = GateLease{Gate: leaseGate(gate.Name, gate.Definition), Base: gate.Base}
			},
			accept: func(record *AttemptRecord, result AttemptResult) {
				record.GateResult = result.Gate
			},
			decode: decodeInputs[*GateRun],
		},
		KindRebase: {
			want: wantRebase,
			validate: func(g Grant) error {
				rebase, ok := g.Rebase()
				if !ok || rebase.Onto == "" || g.Role != RebaseRole {
					return errors.New("attempt grant requires an onto commit exactly for a rebase")
				}
				if g.ReviewedHead != "" {
					return errors.New("a mechanical grant cannot carry a reviewed head")
				}
				if len(rebase.Turns) != 0 && (g.Profile != "" || len(g.Rates) != 0) {
					return errors.New("a rebase with turns carries profiles and rates on its turns")
				}
				roles := make(map[string]bool, len(rebase.Turns))
				for _, turn := range rebase.Turns {
					if turn.Role == "" || turn.Role == RebaseRole || roles[turn.Role] {
						return fmt.Errorf("invalid or repeated rebase turn role %q", turn.Role)
					}
					if _, err := agent.ParseProfile(turn.Profile); err != nil {
						return fmt.Errorf("rebase turn %q: %w", turn.Role, err)
					}
					roles[turn.Role] = true
				}
				return nil
			},
			resolve: func(_ *Leases, job *Job, cfg target.Config, _ string, report SyncReport) (bool, bool) {
				return !resolveMechanical(job, cfg, report), false
			},
			lease: func(_ *Leases, lease *LeaseGrant, job Job, cfg target.Config, _ bool) {
				lease.Role, lease.Inputs = job.Role, job.Inputs.KindInputs
				lease.Check, lease.Flakes = cfg.Commands.Check, cfg.Check.Flakes
			},
			accept: func(record *AttemptRecord, result AttemptResult) {
				record.RebaseResult = result.Rebase
			},
			decode: decodeInputs[RebaseInputs],
		},
	}
}

func decodeInputs[T KindInputs](data json.RawMessage) (KindInputs, error) {
	var value T
	if string(data) == "null" {
		return nil, errors.New("lease inputs require a value")
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func wantRebase(_ *Leases, job *Job) (bool, error) {
	if job.StartHead == "" || job.Branch == "" || job.Role != "" || job.Profile != "" ||
		job.Brief != "" || len(job.Files) != 0 || len(job.Slots) != 0 ||
		job.InitialBranchHead != nil || job.ResultContext != nil {
		return false, errors.New("rebase job requires a head and branch and cannot carry model or gate inputs")
	}
	job.Role, job.WritesBranch = RebaseRole, true
	if err := validateGrant(job.Grant); err != nil {
		return false, err
	}
	rebase, _ := job.Rebase()
	rebase.Turns = slices.Clone(rebase.Turns)
	for i := range rebase.Turns {
		rebase.Turns[i].Rates = maps.Clone(rebase.Turns[i].Rates)
	}
	job.Inputs = LeaseInputs{rebase}
	return true, nil
}

func wantGate(l *Leases, job *Job) (bool, error) {
	want, ok := job.Inputs.KindInputs.(GateWant)
	if !ok {
		return false, errors.New("job cannot supply a resolved gate")
	}
	if job.StartHead == "" || job.Role != "" || job.Profile != "" || job.Brief != "" ||
		job.WritesBranch || job.Branch != "" || job.InitialBranchHead != nil {
		return false, errors.New("gate job requires a head and cannot carry model or branch write inputs")
	}
	cfg, commit, _ := l.store.Target()
	if want.ConfigCommit != "" && want.ConfigCommit != commit {
		l.store.Requeue(Key{Kind: WorkItem, ID: job.WorkItem})
		return false, nil
	}
	resolved, err := resolveGate(cfg, commit, want.Name)
	if err != nil {
		return false, err
	}
	grant := job.Grant
	grant.Inputs = LeaseInputs{resolved}
	return true, validateGrant(grant)
}

// boundConfigCommit reads the config constraint from demand before resolution.
func boundConfigCommit(job Job) string {
	want, _ := job.Inputs.KindInputs.(GateWant)
	return want.ConfigCommit
}

func resolveGate(cfg target.Config, commit, name string) (*GateRun, error) {
	if commit == "" {
		return nil, errors.New("gate job requires a recorded target configuration")
	}
	gate, ok := cfg.Gates[name]
	if !ok || len(gate.Command) == 0 {
		return nil, fmt.Errorf("%q is not a configured runner gate", name)
	}
	return &GateRun{Name: name, Definition: gate, ConfigCommit: commit}, nil
}

func leaseGate(name string, gate target.Gate) LeaseGate {
	return LeaseGate{
		Name:     name,
		Command:  gate.Command,
		Host:     gate.Host,
		Timeout:  gate.Timeout.Duration,
		Request:  gate.Request,
		Requires: gate.Requires,
	}
}

func resolveGateJob(l *Leases, job *Job, cfg target.Config, commit string, report SyncReport) (bool, bool) {
	want := job.Inputs.KindInputs.(GateWant)
	if want.ConfigCommit != "" && want.ConfigCommit != commit {
		l.store.Requeue(Key{Kind: WorkItem, ID: job.WorkItem})
		return true, true
	}
	if want.Base != "" && !report.SupportsGateBase {
		return true, false
	}
	resolved, err := resolveGate(cfg, commit, want.Name)
	if err != nil {
		slog.Warn("drop gate job", "work_item", job.WorkItem, "error", err)
		return true, true
	}
	resolved.Base = want.Base
	job.Inputs = LeaseInputs{resolved}
	job.Labels = resolved.Definition.Requires
	return !resolveMechanical(job, cfg, report), false
}

func resolveMechanical(job *Job, cfg target.Config, report SyncReport) bool {
	if len(cfg.Environment.Systems) != 0 && !slices.ContainsFunc(cfg.Environment.Systems, func(system string) bool {
		return slices.Contains(report.Labels, systemLabelPrefix+system)
	}) {
		return false
	}
	job.Slots, job.Build = map[string]int{"build": 1}, true
	return true
}

func isJourneyRunner(job Job) bool {
	return job.Kind() == KindRole && job.Role == "journey-runner"
}

func roleLease(l *Leases, lease *LeaseGrant, job Job, cfg target.Config, resume bool) {
	lease.Inputs = RoleInputs{}
	lease.Role, lease.Profile, lease.Brief = job.Role, job.Profile, job.Brief
	// With zero wait, work of either priority resumes on its holder
	// when that runner can take the lease now.
	if resume {
		lease.Resume, lease.ResumeBrief = job.Resume, job.ResumeBrief
	}
	lease.ReviewedHead = job.ReviewedHead
	lease.Fix, lease.Context, lease.Focused = cfg.Commands.Fix, cfg.Commands.Context, cfg.Commands.Focused
	lease.Check, lease.Flakes = cfg.Commands.Check, cfg.Check.Flakes
	lease.Rounds, lease.Journeys = job.Rounds, cfg.Journeys
	lease.JourneySetup = job.JourneySetup
	lease.WorldHold = l.cfg.WorldHold
	// Reply admission can shorten tails on this candidate without
	// changing the files in queued demand.
	lease.Files = maps.Clone(job.Files)
	lease.ResultContext = job.ResultContext
	if inputs, ok := job.Inputs.KindInputs.(RoleInputs); ok && inputs.Architecture != nil {
		lease.ResultContext = &ResultContext{Architecture: inputs.Architecture, RequiredSection: inputs.RequiredSection}
	}
	if job.Role == "planner" && (lease.ResultContext == nil || lease.ResultContext.RequestKind == "") {
		facts := ResultContext{}
		if lease.ResultContext != nil {
			facts = *lease.ResultContext
		}
		facts.RequestKind = "plan"
		if job.JourneyRequestGeneration != 0 {
			facts.RequestKind = "journey"
		}
		facts.MarkConfigured = len(cfg.Labels.UserFacing) != 0
		lease.ResultContext = &facts
	}
	lease.TrimFileTails = job.TrimFileTails
	lease.WholeFiles = job.WholeFiles
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		gate := cfg.Gates[name]
		if len(gate.Command) != 0 {
			lease.Gates = append(lease.Gates, leaseGate(name, gate))
		}
	}
}
