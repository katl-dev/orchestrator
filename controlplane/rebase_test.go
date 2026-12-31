package controlplane

import (
	"bytes"
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/measures"
)

// Reject invalid inputs and grants without build capacity or a supported
// system. A rebase without turns stays out of model measures.
func TestRebaseLeaseAdmissionAndMeasures(t *testing.T) {
	leases, _ := testLeases(t)
	config := leaseTestTarget + "\n[environment]\nsystems = [\"x86_64-linux\"]\n"
	if err := leases.store.RecordTarget([]byte(config), "config"); err != nil {
		t.Fatal(err)
	}
	job := Job{Grant: Grant{WorkItem: "1", Branch: "wi-1", StartHead: "head", Inputs: LeaseInputs{RebaseInputs{Onto: "onto"}}}}
	for name, change := range map[string]func(*Job){
		"missing head":   func(j *Job) { j.StartHead = "" },
		"missing onto":   func(j *Job) { j.Inputs = LeaseInputs{RebaseInputs{}} },
		"missing branch": func(j *Job) { j.Branch = "" },
		"role":           func(j *Job) { j.Role = "reviewer" },
		"profile":        func(j *Job) { j.Profile = "test/m/default" },
		"brief":          func(j *Job) { j.Brief = "review" },
		"gate":           func(j *Job) { j.Inputs = LeaseInputs{GateWant{Name: "vm"}} },
		"files":          func(j *Job) { j.Files = map[string][]byte{"input": nil} },
		"slots":          func(j *Job) { j.Slots = map[string]int{"build": 1} },
		"initial head":   func(j *Job) { j.InitialBranchHead = &j.StartHead },
		"context":        func(j *Job) { j.ResultContext = &ResultContext{} },
	} {
		invalid := job
		change(&invalid)
		if err := leases.Want(invalid); err == nil {
			t.Errorf("accepted rebase job with %s", name)
		}
	}
	resolver := TurnGrant{Role: "resolver", Profile: "test/m/default"}
	for name, turns := range map[string][]TurnGrant{
		"missing turn role":    {{Profile: resolver.Profile}},
		"missing turn profile": {{Role: resolver.Role}},
		"invalid turn profile": {{Role: resolver.Role, Profile: "test/m"}},
		"rebase turn role":     {{Role: RebaseRole, Profile: resolver.Profile}},
		"repeated turn role":   {resolver, {Role: resolver.Role, Profile: "other/m/default"}},
	} {
		invalid := job
		invalid.Inputs = LeaseInputs{RebaseInputs{Onto: "onto", Turns: turns}}
		if err := leases.Want(invalid); err == nil {
			t.Errorf("accepted rebase job with %s", name)
		}
	}
	wantJob(t, leases, job)
	for _, report := range []SyncReport{
		{Labels: []string{"system/x86_64-linux"}},
		{FreeSlots: map[string]int{"build": 1}, Labels: []string{"system/aarch64-linux"}},
		{FreeSlots: map[string]int{"build": 1}, Labels: []string{"system/x86_64-linux"}, BuildQueued: true},
	} {
		if got := syncRunner(t, leases, "worker", report).Granted; len(got) != 0 {
			t.Fatalf("runner admitted despite incompatible capacity: %+v", report)
		}
	}
	granted := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{
		FreeSlots: map[string]int{"build": 1},
		Labels:    []string{"system/x86_64-linux"},
	}))
	record, err := leases.store.Attempt(t.Context(), granted.ID)
	rebase, _ := record.Rebase()
	want, _ := job.Rebase()
	if err != nil || record.Role != RebaseRole || !record.WritesBranch || rebase.Onto != want.Onto {
		t.Fatalf("rebase grant = %+v (%v)", record, err)
	}
	if data := attemptSnapshot(t, leases.store, granted.ID).Data; bytes.Contains(data, []byte(`"turns"`)) {
		t.Fatalf("rebase without turns stored a turns key: %s", data)
	}
	result := AttemptResult{Outcome: measures.OutcomeDone, Rebase: &RebaseResult{Status: "checks", Report: "failed"}}
	if _, apply, err := leases.store.EndAttempt(t.Context(), granted.ID, result); err != nil || !apply {
		t.Fatalf("result was not admitted: %t (%v)", apply, err)
	}
	if got, err := leases.store.measureAttempts(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("rebase entered model measures: %+v (%v)", got, err)
	}
}

// Reject a grant missing a required harness, holding an agent slot or
// allowing the caller to change the queued turn profile or rates.
func TestRebaseTurnAdmission(t *testing.T) {
	leases, _ := testLeases(t)
	turns := []TurnGrant{
		{Role: "resolver", Profile: "test/m/default", Rates: map[string]agent.Price{"m": {Input: 2}}},
		{Role: "fixer", Profile: "other/n/default"},
	}
	job := Job{Grant: Grant{
		WorkItem:  "1",
		Branch:    "wi-1",
		StartHead: "head",
		Inputs:    LeaseInputs{RebaseInputs{Onto: "onto", Turns: turns}},
	}}
	invalid := job
	invalid.Rates = turns[0].Rates
	if err := leases.Want(invalid); err == nil {
		t.Fatal("accepted rates on the rebase lease itself")
	}
	wantJob(t, leases, job)
	turns[0].Rates["m"] = agent.Price{Input: 10}
	turns[0].Profile = "changed/m/default"
	report := SyncReport{FreeSlots: map[string]int{"build": 1}}
	for _, labels := range [][]string{nil, {"test"}, {"other"}} {
		report.Labels = labels
		if got := syncRunner(t, leases, "worker", report).Granted; len(got) != 0 {
			t.Fatalf("granted rebase with only labels %v", labels)
		}
	}
	report.Labels = []string{"test", "other"}
	lease := oneGrant(t, syncRunner(t, leases, "worker", report))
	want := []TurnGrant{
		{Role: "resolver", Profile: "test/m/default", Rates: map[string]agent.Price{"m": {Input: 2}}},
		{Role: "fixer", Profile: "other/n/default"},
	}
	if lease.Role != RebaseRole || lease.Profile != "" || !maps.Equal(lease.Slots, map[string]int{"build": 1}) ||
		!reflect.DeepEqual(lease.Inputs.(RebaseInputs).Turns, want) {
		t.Fatalf("rebase lease = %+v", lease)
	}
	record := checkAttempt(t, leases, lease.ID, measures.StateOpen)
	rebase, _ := record.Rebase()
	if record.Role != RebaseRole || record.Profile != "" || len(record.Rates) != 0 || !reflect.DeepEqual(rebase.Turns, want) {
		t.Fatalf("stored rebase grant = %+v", record.Grant)
	}
}

// Reject additive or last-write-wins reports, misplaced rates and usage,
// holder mismatches, and loss of spend arriving after settlement.
func TestRebaseTurnUsageThroughSync(t *testing.T) {
	leases, _ := testLeases(t)
	const profile = "test/m/default"
	leases.cfg.Rate = func(grant Grant, model string) (agent.Price, bool) {
		return agent.Price{Input: 3}, grant.Profile == profile && model == "extra"
	}
	wantJob(t, leases, Job{Grant: Grant{
		WorkItem:  "1",
		Branch:    "wi-1",
		StartHead: "head",
		Inputs: LeaseInputs{RebaseInputs{
			Onto: "onto",
			Turns: []TurnGrant{
				{Role: "resolver", Profile: profile, Rates: map[string]agent.Price{"m": {Input: 2}}},
				{Role: "fixer", Profile: "test/n/default"},
			},
		}},
	}})
	lease := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{
		FreeSlots: map[string]int{"build": 1},
		Labels:    []string{"test"},
	}))
	read := func() AttemptRecord {
		t.Helper()
		record, err := leases.store.Attempt(t.Context(), lease.ID)
		if err != nil || len(record.Usage) != 0 || record.UsageSequence != 0 || record.UsageFinal {
			t.Fatalf("rebase attempt = %+v (%v)", record, err)
		}
		return record
	}
	send := func(runner string, generation int64, result *AttemptResult, turns ...TurnUsage) SyncAnswer {
		t.Helper()
		return syncRunner(t, leases, runner, SyncReport{Attempts: []AttemptReport{{
			ID:         lease.ID,
			Generation: generation,
			Result:     result,
			Turns:      turns,
		}}})
	}
	first := TurnUsage{
		Role: "resolver",
		Usage: UsageSnapshot{
			Sequence:            2,
			Usage:               map[string]agent.Tokens{"m": {Input: 1_000_000}, "extra": {Input: 2_000_000}},
			Compactions:         1,
			CompactionsObserved: true,
			Loads:               map[agent.LoadKind]map[string]agent.Tokens{agent.LoadStart: {"m": {Input: 100}}},
			LoadsObserved:       true,
		},
	}
	send("worker", lease.Generation, nil, first)
	wantRates := map[string]agent.Price{"m": {Input: 2}, "extra": {Input: 3}}
	want := []TurnRecord{{
		TurnGrant:     TurnGrant{Role: "resolver", Profile: profile, Rates: wantRates},
		UsageSnapshot: first.Usage,
	}}
	check := func() {
		t.Helper()
		record := read()
		rebase, _ := record.Rebase()
		if !reflect.DeepEqual(record.Turns, want) || !maps.Equal(rebase.Turns[0].Rates, map[string]agent.Price{"m": {Input: 2}}) {
			t.Fatalf("recorded turns = %+v, want %+v (grant %+v)", record.Turns, want, rebase)
		}
	}
	check()
	send("worker", lease.Generation, nil, first)
	check()
	replay := TurnUsage{
		Role:  "resolver",
		Final: true,
		Usage: UsageSnapshot{Sequence: 2, Usage: map[string]agent.Tokens{"m": {Input: 4_000_000}}},
	}
	send("worker", lease.Generation, nil, replay)
	check()
	replay.Usage.Sequence = 1
	send("worker", lease.Generation, nil, replay)
	check()

	second := first
	second.Usage.Sequence = 3
	second.Usage.Usage = map[string]agent.Tokens{"m": {Input: 2_000_000}, "extra": {Input: 3_000_000}}
	second.Final = true
	send("wrong-runner", lease.Generation, nil, second)
	send("worker", lease.Generation+1, nil, second)
	send("worker", lease.Generation, nil, TurnUsage{Role: "ungranted", Usage: second.Usage})
	check()

	fixer := TurnUsage{
		Role:  "fixer",
		Final: true,
		Usage: UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{"n": {Input: 20}}},
	}
	send("worker", lease.Generation, &AttemptResult{
		Outcome: measures.OutcomeDone,
		Rebase:  &RebaseResult{Status: "checks", Report: "failed"},
	}, second, fixer)
	want[0].UsageSnapshot, want[0].Final = second.Usage, true
	want = append(want, TurnRecord{
		TurnGrant:     TurnGrant{Role: "fixer", Profile: "test/n/default"},
		UsageSnapshot: fixer.Usage,
		Final:         true,
	})
	check()
	if settled, err := leases.store.SettleApplied(t.Context(), lease.ID); err != nil || !settled {
		t.Fatalf("settle rebase = %t (%v)", settled, err)
	}
	fixer.Usage = UsageSnapshot{Sequence: 2, Usage: map[string]agent.Tokens{"n": {Input: 30}}}
	send("worker", lease.Generation, nil, fixer)
	want[1].UsageSnapshot = fixer.Usage
	check()
}

// Reject measures that omit the reported turn or include an unused turn.
func TestRebaseTurnMeasures(t *testing.T) {
	leases, _ := testLeases(t)
	const profile = "test/m/default"
	wantJob(t, leases, Job{Grant: Grant{
		WorkItem:  "1",
		Branch:    "wi-1",
		StartHead: "head",
		Inputs: LeaseInputs{RebaseInputs{
			Onto: "onto",
			Turns: []TurnGrant{
				{Role: "resolver", Profile: profile, Rates: map[string]agent.Price{"m": {Input: 2}}},
				{Role: "fixer", Profile: "test/n/default"},
			},
		}},
	}})
	lease := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{
		FreeSlots: map[string]int{"build": 1},
		Labels:    []string{"test"},
	}))
	syncRunner(t, leases, "worker", SyncReport{Attempts: []AttemptReport{{
		ID:         lease.ID,
		Generation: lease.Generation,
		Result:     &AttemptResult{Outcome: measures.OutcomeDone},
		Turns: []TurnUsage{{
			Role:  "resolver",
			Final: true,
			Usage: UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{"m": {Input: 2_000_000}}},
		}},
	}}})
	if settled, err := leases.store.SettleApplied(t.Context(), lease.ID); err != nil || !settled {
		t.Fatalf("settle rebase = %t (%v)", settled, err)
	}
	attempts, err := leases.store.measureAttempts(t.Context())
	if err != nil || len(attempts) != 1 || attempts[0].Role != "resolver" || attempts[0].Profile != profile {
		t.Fatalf("measured attempts = %+v (%v)", attempts, err)
	}
	figures, err := measures.Compute(measures.Records{Attempts: attempts}, time.Now())
	key := measures.WindowRoleClass{Window: measures.Window7Days, Role: "resolver", Class: measures.ClassUseful}
	if err != nil || figures.SpendDollars[key] != 4 {
		t.Fatalf("spend by role = %v (%v)", figures.SpendDollars, err)
	}
}
