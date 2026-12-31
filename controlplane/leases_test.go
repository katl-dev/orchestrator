package controlplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

const leaseTestTarget = `[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
`

func testLeases(t *testing.T) (*Leases, *time.Duration) {
	t.Helper()
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	if err := store.RecordTarget([]byte(leaseTestTarget), "config"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var offset time.Duration
	return NewLeases(store, LeaseConfig{Now: func() time.Time { return start.Add(offset) }}), &offset
}

// Invalid files must be refused when demand is posted, before it can be granted.
func TestWantRefusesInvalidLeaseFiles(t *testing.T) {
	leases, _ := testLeases(t)
	const name = "build.log"
	data := make([]byte, apitransport.MaxLeaseFilesSize)
	oversized := map[string][]byte{name: data}
	overhead := apitransport.LeaseFilesSize(oversized) - len(data)
	oversized[name] = data[:apitransport.MaxLeaseFilesSize+1-overhead]

	job := Job{Grant: Grant{WorkItem: "1", Role: "author"}}
	for _, name := range []string{"", "..", "dir/file.log", "check-1.log", strings.Repeat("a", 256)} {
		job.Files = map[string][]byte{name: nil}
		if err := leases.Want(job); err == nil {
			t.Errorf("accepted lease file name %q", name)
		}
	}
	job.Files = oversized
	if size := apitransport.LeaseFilesSize(oversized); size != apitransport.MaxLeaseFilesSize+1 {
		t.Fatalf("oversized fixture encodes to %d bytes, want %d", size, apitransport.MaxLeaseFilesSize+1)
	}
	if err := leases.Want(job); err == nil {
		t.Error("accepted lease files one byte over the limit")
	}
	job.Files = map[string][]byte{name: nil}
	job.WholeFiles = []string{"unknown.json"}
	if err := leases.Want(job); err == nil {
		t.Error("accepted a whole file that is missing from the lease")
	}
	if grants := syncRunner(t, leases, "worker", SyncReport{}).Granted; len(grants) != 0 {
		t.Fatalf("rejected demand yielded %d grants", len(grants))
	}
}

func TestLeaseRequiresValidTarget(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	leases := NewLeases(store, LeaseConfig{})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}, Rounds: 5})
	if reply := syncRunner(t, leases, "a", SyncReport{}); len(reply.Granted) != 0 {
		t.Fatalf("granted work without a target: %+v", reply.Granted)
	}
	valid := []byte("[commands]\ncheck = [\"check-a\"]\nfix = [[\"fix-a\"]]\ntimeout = \"1m\"\n[priority]\nfield = \"Priority\"\noptions = [\"p0\"]\n[labels]\ndesign = [\"design\"]\nspike = [\"spike\"]\nbug = [\"bug\"]\narea_prefix = \"area/\"\n")
	if err := store.RecordTarget(valid, "c1"); err != nil {
		t.Fatal(err)
	}
	invalid := []byte("[commands]\ncheck = [\"check-b\"]\ntimeout = \"invalid\"\n")
	if err := store.RecordTarget(invalid, "c2"); err == nil {
		t.Fatal("recorded invalid target")
	}
	if err := store.RecordTarget(valid, ""); err == nil {
		t.Fatal("recorded target without a commit")
	}
	cfg, commit, ok := store.Target()
	if !ok || commit != "c1" {
		t.Fatalf("Target commit = %q, configured = %v, want c1", commit, ok)
	}
	cfg.Commands.Check[0] = "modified"
	cfg.Commands.Fix[0][0] = "modified"
	grant := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	if grant.ConfigCommit != "c1" || !slices.Equal(grant.Check, []string{"check-a"}) ||
		len(grant.Fix) != 1 || !slices.Equal(grant.Fix[0], []string{"fix-a"}) ||
		grant.Timeout != time.Minute || grant.Rounds != 5 {
		t.Fatalf("grant = %+v, want operations from c1 with a round limit of 5", grant)
	}
}

func TestAssembleWithoutTarget(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	leases := NewLeases(store, LeaseConfig{})
	job := Job{Grant: Grant{WorkItem: "1", Role: "author"}, Brief: "brief"}
	want := LeaseGrant{WorkItem: "1", Role: "author", Brief: "brief", Rounds: 3, WorldHold: 2 * time.Hour, Inputs: RoleInputs{}}
	if got := leases.Assemble(job); !reflect.DeepEqual(got, want) {
		t.Fatalf("assembled lease without target = %+v, want %+v", got, want)
	}
}

// A preflight builder that omits any of a role lease's dispatch data can
// approve a lease that will never fit through sync admission.
func TestAssembleMatchesGrantedLease(t *testing.T) {
	const commands = `check = ["test"]
prepare = ["prepare"]
refresh = ["refresh"]
fix = [["fix", "arg"]]
context = ["context"]
focused = ["focused"]`
	config := strings.Replace(leaseTestTarget, `check = ["test"]`, commands, 1) + `
[environment]
shell = "fixture"
systems = ["x86_64-linux"]
cache_variable = "BUILD_CACHE"
paths = ["/dev/kvm"]
[check]
flakes = "flakes.txt"
[gates.vm]
command = ["vm"]
host = true
requires = ["kvm"]
timeout = "1h"
request = { select = "^TestVM", max = 5 }
[journeys]
build = ["build"]
up = ["up"]
clean = ["clean"]
requires = ["images"]
timeout = "1h"
`
	for _, tc := range []struct {
		name   string
		p0     bool
		rounds int
	}{
		{name: "ordinary", rounds: 4},
		{name: "top", p0: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leases, _ := testLeases(t)
			if err := leases.store.RecordTarget([]byte(config), "configured-head"); err != nil {
				t.Fatal(err)
			}
			job := Job{
				Grant: Grant{
					WorkItem:     "7",
					Role:         "author",
					Profile:      "fixture/write/medium",
					StartHead:    "start-head",
					ReviewedHead: "reviewed-head",
					WritesBranch: true,
					Branch:       "work/7",
				},
				Brief:         "full brief",
				Resume:        "session",
				Holder:        "worker",
				ResumeBrief:   "resume brief",
				Slots:         map[string]int{"agent": 1},
				P0:            tc.p0,
				Rounds:        tc.rounds,
				Files:         map[string][]byte{"build.log": []byte("diagnostics")},
				TrimFileTails: true,
				ResultContext: &ResultContext{LaterRound: true, EarlierFindings: 1, FollowUpKeys: []string{"next"}},
			}
			assembled := leases.Assemble(job)
			wantJob(t, leases, job)
			var captured LeaseGrant
			granted := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{
				Labels:    []string{"fixture"},
				FreeSlots: map[string]int{"agent": 1},
				AdmitGrant: func(_ SyncAnswer, candidate *LeaseGrant) bool {
					captured = *candidate
					return true
				},
			}))
			if !reflect.DeepEqual(captured, granted) || captured.ID == "" || captured.Generation == 0 || captured.Resume != job.Resume {
				t.Fatalf("admission candidate = %+v, granted = %+v", captured, granted)
			}
			captured.ID, captured.Generation = "", 0
			captured.Resume, captured.ResumeBrief = "", ""
			if !reflect.DeepEqual(assembled, captured) {
				t.Errorf("assembled lease = %+v, want %+v", assembled, captured)
			}
		})
	}
}

// A reconcile may keep preparing a brief for a generation another Sync
// already granted. Even after that lease expires, the stale brief is unusable.
func TestLeaseRejectsStaleBriefGeneration(t *testing.T) {
	leases, _ := testLeases(t)
	job := Job{Grant: Grant{WorkItem: "7", Role: "planner"}, Generation: 1}
	wantJob(t, leases, job)
	first := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{}))
	wantJob(t, leases, job)
	if _, err := leases.store.ExpireAttempt(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	if grants := syncRunner(t, leases, "worker", SyncReport{}).Granted; len(grants) != 0 {
		t.Fatalf("stale demand granted %+v", grants)
	}
	job.Generation = 2
	wantJob(t, leases, job)
	second := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{}))
	if second.Generation != 2 {
		t.Fatalf("generation = %d, want 2", second.Generation)
	}
}

func TestModelLeaseCarriesDefaultWorldHold(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	if err := store.RecordTarget([]byte(leaseTestTarget), "config"); err != nil {
		t.Fatal(err)
	}
	leases := NewLeases(store, LeaseConfig{})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}})
	grant := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	if grant.WorldHold != 2*time.Hour {
		t.Errorf("world hold = %v, want 2h", grant.WorldHold)
	}
}

func TestLeaseCarriesOnlyRunnerGates(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	const config = `
[commands]
check = ["check"]
timeout = "1m"

[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"

[gates.vm]
command = ["vm"]
host = true
requires = ["libvirt"]
timeout = "1h"
request = { select = "^TestVM", max = 5 }

[gates.ci]
checks = [{ base = "*", name = "CI" }]
timeout = "1h"

[journeys]
build = ["build"]
up = ["up"]
clean = ["clean"]
requires = ["images"]
timeout = "1h"
`
	if err := store.RecordTarget([]byte(config), "c1"); err != nil {
		t.Fatal(err)
	}
	leases := NewLeases(store, LeaseConfig{})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}})
	grant := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	want := LeaseGate{Name: "vm", Command: []string{"vm"}, Host: true, Timeout: time.Hour, Requires: []string{"libvirt"}}
	if len(grant.Gates) != 1 {
		t.Fatalf("grant gates = %+v, want only %+v", grant.Gates, want)
	}
	if gate := grant.Gates[0]; gate.Name != want.Name || !slices.Equal(gate.Command, want.Command) ||
		gate.Host != want.Host || gate.Timeout != want.Timeout || !slices.Equal(gate.Requires, want.Requires) {
		t.Fatalf("grant gate = %+v, want %+v", gate, want)
	}
	if request := grant.Gates[0].Request; request == nil || request.Select != "^TestVM" || request.Max != 5 {
		t.Fatalf("grant gate request = %+v, want select ^TestVM and max 5", request)
	}
	if !slices.Equal(grant.Journeys.Requires, []string{"images"}) {
		t.Errorf("journeys requires = %q, want images", grant.Journeys.Requires)
	}
}

func syncRunner(t *testing.T, leases *Leases, name string, report SyncReport) SyncAnswer {
	t.Helper()
	answer, err := leases.Sync(t.Context(), name, report)
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

func wantJob(t *testing.T, leases *Leases, job Job) {
	t.Helper()
	if err := leases.Want(job); err != nil {
		t.Fatal(err)
	}
}

func oneGrant(t *testing.T, answer SyncAnswer) LeaseGrant {
	t.Helper()
	if len(answer.Granted) != 1 {
		t.Fatalf("grants = %+v, want one", answer.Granted)
	}
	return answer.Granted[0]
}

func reconcileRunner(t *testing.T, leases *Leases, name string) time.Duration {
	t.Helper()
	after, err := leases.ReconcileRunner(t.Context(), Key{Kind: Runner, ID: name})
	if err != nil {
		t.Fatal(err)
	}
	return after
}

func checkAttempt(t *testing.T, leases *Leases, id string, state measures.State) AttemptRecord {
	t.Helper()
	attempt, err := leases.store.Attempt(t.Context(), id)
	if err != nil || attempt.State != state {
		t.Fatalf("attempt %s state = %q, want %q (error %v)", id, attempt.State, state, err)
	}
	return attempt
}

func TestRunnerRegistrationAndLoss(t *testing.T) {
	leases, offset := testLeases(t)
	key := Key{Kind: Runner, ID: "a"}
	report := SyncReport{Build: "build-1", Labels: []string{"kvm", "x"}, FreeSlots: map[string]int{"agent": 2}, BuildQueued: true}

	syncRunner(t, leases, key.ID, report)
	resource, err := leases.store.Get(t.Context(), key)
	if err != nil || resource.Phase != "healthy" {
		t.Fatalf("first sync: runner = %+v, error = %v", resource, err)
	}
	var record runnerRecord
	if err := json.Unmarshal(resource.Data, &record); err != nil {
		t.Fatal(err)
	}
	if record.Name != key.ID || record.Build != report.Build || !slices.Equal(record.Labels, report.Labels) ||
		!maps.Equal(record.FreeSlots, report.FreeSlots) || !record.BuildQueued || !record.LastSync.Equal(leases.start) {
		t.Fatalf("registered runner = %+v", record)
	}
	events := []phaseEvent{{"", "healthy", "registered"}}
	assertPhases(t, leases.store, key, events)

	*offset = time.Minute - time.Second
	if after := reconcileRunner(t, leases, key.ID); after != time.Second {
		t.Fatalf("next check = %s, want 1s", after)
	}
	*offset = time.Minute
	reconcileRunner(t, leases, key.ID)
	reconcileRunner(t, leases, key.ID)
	lost, err := leases.store.Get(t.Context(), key)
	if err != nil || lost.Phase != "lost" || lost.Revision != resource.Revision+1 {
		t.Fatalf("lost runner = %+v, error = %v", lost, err)
	}
	events = append(events, phaseEvent{"healthy", "lost", "no sync within 1m0s"})
	assertPhases(t, leases.store, key, events)

	syncRunner(t, leases, key.ID, report)
	assertPhases(t, leases.store, key, append(events, phaseEvent{"lost", "healthy", "sync"}))
}

func TestLeaseAdmission(t *testing.T) {
	leases, _ := testLeases(t)
	slots := map[string]int{"agent": 1}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "kvm", Role: "author"}, Labels: []string{"kvm"}, Slots: slots})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "profile", Role: "author", Profile: "x/m/e"}, Slots: slots})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "build", Role: "author"}, Build: true, Slots: slots})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "plan", Role: "author"}, Slots: slots, Order: 1})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "p0", Role: "author"}, Slots: slots, P0: true, Order: 2})

	// With ample capacity each ineligible job would leak into this answer
	// if its individual admission condition were missing.
	answer := syncRunner(t, leases, "a", SyncReport{FreeSlots: map[string]int{"agent": 5}, BuildQueued: true})
	var items []string
	for _, lease := range answer.Granted {
		items = append(items, lease.WorkItem)
	}
	if !slices.Equal(items, []string{"p0", "plan"}) {
		t.Fatalf("admitted work = %v, want [p0 plan]", items)
	}
	if got := oneGrant(t, syncRunner(t, leases, "a", SyncReport{Labels: []string{"x", "kvm"}, FreeSlots: slots, BuildQueued: true})); got.WorkItem != "kvm" {
		t.Fatalf("first eligible work = %q, want kvm by WorkItem ID", got.WorkItem)
	}
	if got := oneGrant(t, syncRunner(t, leases, "a", SyncReport{Labels: []string{"x"}, FreeSlots: slots, BuildQueued: true})); got.WorkItem != "profile" {
		t.Fatalf("admitted work = %q, want profile", got.WorkItem)
	}
	if got := oneGrant(t, syncRunner(t, leases, "a", SyncReport{FreeSlots: slots})); got.WorkItem != "build" {
		t.Fatalf("admitted work = %q, want build after the queue drains", got.WorkItem)
	}
}

// Reject checking dependencies only before preparing a grant. The runner has
// room for the candidate when Scope publishes a blocker or starts a resync.
func TestLeaseChecksDependenciesAtGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
	}{{"open blocker", false}, {"pending graph", true}} {
		t.Run(tc.name, func(t *testing.T) {
			leases, offset := testLeases(t)
			store := leases.store
			const number = 17
			key := IssueKey(number)
			job := Job{
				Grant:       Grant{WorkItem: key.ID, Role: "author", WritesBranch: true, Branch: "wi-17"},
				Resume:      "session",
				Holder:      "offline",
				ResumeBrief: "resume",
			}
			wantJob(t, leases, job)
			cfg, _, _ := store.Target()
			sessionWait := cfg.Work.SessionWait.Other.Duration
			*offset = sessionWait
			prepared, requeued := false, false
			unsubscribe := store.Subscribe(func(changed Key) {
				if changed == key {
					requeued = true
				}
			})
			defer unsubscribe()
			answer := syncRunner(t, leases, "worker", SyncReport{
				AdmitGrant: func(_ SyncAnswer, _ *LeaseGrant) bool {
					prepared = true
					if tc.pending {
						store.AwaitDependencyGraph()
					} else {
						store.ReplaceDependencies(store.DependencyGraphGeneration(), map[int]DependencyFact{number: {Waiting: true}})
					}
					// Observe the grant's own notification after this point.
					requeued = false
					return true
				},
			})
			if !prepared || !requeued || len(answer.Granted) != 0 {
				t.Fatalf("prepared = %t, requeued = %t, grants = %v", prepared, requeued, answer.Granted)
			}
			if attempts, err := store.WorkItemAttempts(t.Context(), key.ID); err != nil || len(attempts) != 0 {
				t.Fatalf("attempts = %v, error = %v", attempts, err)
			}
			store.ReplaceDependencies(store.DependencyGraphGeneration(), nil)
			if grants := syncRunner(t, leases, "worker", SyncReport{}).Granted; len(grants) != 0 {
				t.Fatalf("stale demand granted after graph cleared: %v", grants)
			}
			wantJob(t, leases, job)
			if !tc.pending {
				if grants := syncRunner(t, leases, "worker", SyncReport{}).Granted; len(grants) != 0 {
					t.Fatalf("confirmed blocker did not clear the old session wait: %v", grants)
				}
				*offset += sessionWait
			}
			if grant := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{})); grant.Resume != "" {
				t.Fatalf("fallback grant resumed the offline runner's session: %+v", grant)
			}
		})
	}
}

func TestRepostedDemandWaitsForExpiry(t *testing.T) {
	leases, offset := testLeases(t)
	job := Job{Grant: Grant{WorkItem: "1", Role: "author"}, P0: true}
	wantJob(t, leases, job)
	first := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	wantJob(t, leases, job)
	if answer := syncRunner(t, leases, "b", SyncReport{}); len(answer.Granted) != 0 {
		t.Fatalf("busy item granted again: %+v", answer)
	}

	*offset = 5 * time.Minute
	reconcileRunner(t, leases, "a")
	checkAttempt(t, leases, first.ID, measures.StateExpired)
	second := oneGrant(t, syncRunner(t, leases, "b", SyncReport{}))
	if second.Generation != 2 || second.ID == first.ID || second.WorkItem != job.WorkItem {
		t.Fatalf("replacement lease = %+v, previous = %+v", second, first)
	}
}

func TestLeaseRenewalIsPerAttempt(t *testing.T) {
	leases, offset := testLeases(t)
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "reported", Role: "author"}, P0: true})
	reported := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "unreported", Role: "author"}, P0: true})
	unreported := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	report := SyncReport{Attempts: []AttemptReport{{ID: reported.ID, Generation: reported.Generation}}}

	for _, elapsed := range []time.Duration{4 * time.Minute, 8 * time.Minute, 12 * time.Minute} {
		*offset = elapsed
		answer := syncRunner(t, leases, "a", report)
		if !slices.Equal(answer.Renewed, []Renewal{{ID: reported.ID, TimeLeft: 5 * time.Minute}}) {
			t.Fatalf("at %s renewed = %+v", elapsed, answer.Renewed)
		}
		reconcileRunner(t, leases, "a")
		checkAttempt(t, leases, reported.ID, measures.StateOpen)
	}
	checkAttempt(t, leases, unreported.ID, measures.StateExpired)
	assertPhases(t, leases.store, Key{Kind: Attempt, ID: reported.ID}, []phaseEvent{{"", "open", "granted"}})
}

func TestPriorityGrace(t *testing.T) {
	leases, offset := testLeases(t)
	// Without a [work] table the design's defaults apply.
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "default-p0", Role: "author"}, P0: true})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "default-plan", Role: "author"}, Order: 1})
	defaults := syncRunner(t, leases, "defaults", SyncReport{Labels: nil, FreeSlots: map[string]int{}})
	for _, grant := range defaults.Granted {
		want := 45 * time.Minute
		if grant.WorkItem == "default-p0" {
			want = 5 * time.Minute
		}
		if grant.TimeLeft != want {
			t.Fatalf("default grace for %s = %s, want %s", grant.WorkItem, grant.TimeLeft, want)
		}
	}
	if len(defaults.Granted) != 2 {
		t.Fatalf("default grants = %+v, want two", defaults.Granted)
	}

	if err := leases.store.RecordTarget([]byte(leaseTestTarget+"[work]\ngrace = { top = \"2m\", other = \"7m\" }\n"), "work"); err != nil {
		t.Fatal(err)
	}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "p0", Role: "author"}, P0: true})
	p0 := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "plan", Role: "author"}})
	plan := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	if p0.TimeLeft != 2*time.Minute || plan.TimeLeft != 7*time.Minute {
		t.Fatalf("grant grace = (%s, %s), want (2m, 7m)", p0.TimeLeft, plan.TimeLeft)
	}

	*offset = 2*time.Minute - time.Millisecond
	reconcileRunner(t, leases, "a")
	checkAttempt(t, leases, p0.ID, measures.StateOpen)
	checkAttempt(t, leases, plan.ID, measures.StateOpen)

	*offset = 2 * time.Minute
	if after := reconcileRunner(t, leases, "a"); after != 5*time.Minute {
		t.Fatalf("next check = %s, want 5m", after)
	}
	checkAttempt(t, leases, p0.ID, measures.StateExpired)
	checkAttempt(t, leases, plan.ID, measures.StateOpen)

	*offset = 7*time.Minute - time.Millisecond
	reconcileRunner(t, leases, "a")
	checkAttempt(t, leases, plan.ID, measures.StateOpen)
	*offset = 7 * time.Minute
	reconcileRunner(t, leases, "a")
	checkAttempt(t, leases, plan.ID, measures.StateExpired)
}

// Reject resetting readiness on reconcile, leaking a session to another
// runner, delaying zero-wait work for a busy holder, or losing a
// resume on a free holder with zero wait.
func TestSessionAffinity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		p0        bool
		holder    bool
		expire    bool
		zeroOther bool
	}{
		{name: "holder", holder: true},
		{name: "fallback", expire: true},
		{name: "expired holder", holder: true, expire: true},
		{name: "urgent fallback", p0: true},
		{name: "urgent holder", p0: true, holder: true},
		{name: "zero wait holder", zeroOther: true, holder: true},
		{name: "zero wait fallback", zeroOther: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leases, offset := testLeases(t)
			work := "[work]\nsession_wait = { top = \"0s\", other = \"7m\" }\n"
			if tc.zeroOther {
				work = "[work]\nsession_wait = { top = \"0s\", other = \"0s\" }\n"
			}
			if err := leases.store.RecordTarget([]byte(leaseTestTarget+work), "work"); err != nil {
				t.Fatal(err)
			}
			job := Job{
				Grant:       Grant{WorkItem: "1", Role: "author", WritesBranch: true, Branch: "wi-1"},
				Resume:      "opaque",
				Holder:      "a",
				ResumeBrief: "check report",
				Brief:       "full context",
				Slots:       map[string]int{"agent": 1},
				P0:          tc.p0,
			}
			wantJob(t, leases, job)
			free := SyncReport{FreeSlots: map[string]int{"agent": 1}}
			if !tc.p0 && !tc.zeroOther {
				*offset = 6 * time.Minute
				wantJob(t, leases, job)
				if got := syncRunner(t, leases, "b", free).Granted; len(got) != 0 {
					t.Fatalf("non-holder leased during wait: %+v", got)
				}
				if tc.expire {
					*offset = 7 * time.Minute
				}
			}
			runner := "a"
			if !tc.holder {
				if got := syncRunner(t, leases, "a", SyncReport{}).Granted; len(got) != 0 {
					t.Fatalf("busy holder leased: %+v", got)
				}
				runner = "b"
			}
			grant := oneGrant(t, syncRunner(t, leases, runner, free))
			if grant.Brief != job.Brief {
				t.Fatalf("fresh brief = %q", grant.Brief)
			}
			if tc.holder && !tc.expire {
				if grant.Resume != job.Resume || grant.ResumeBrief != job.ResumeBrief {
					t.Fatalf("holder grant = %+v", grant)
				}
			} else if grant.Resume != "" || grant.ResumeBrief != "" {
				t.Fatalf("fresh grant includes a resume: %+v", grant)
			}
		})
	}
}

func TestInvalidWorkTableKeepsLastGrace(t *testing.T) {
	leases, _ := testLeases(t)
	if err := leases.store.RecordTarget([]byte(leaseTestTarget+"[work]\ngrace = { top = \"2m\", other = \"7m\" }\n"), "valid"); err != nil {
		t.Fatal(err)
	}
	if err := leases.store.RecordTarget([]byte(leaseTestTarget+"[work]\ngrace = { top = \"x\" }\n"), "invalid"); err == nil {
		t.Fatal("recorded a configuration with an unparsable grace")
	}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}, P0: true})
	if grant := oneGrant(t, syncRunner(t, leases, "a", SyncReport{})); grant.TimeLeft != 2*time.Minute {
		t.Fatalf("grace = %s, want 2m from the last valid configuration", grant.TimeLeft)
	}
}

func TestLeaseGraceRestartsWithController(t *testing.T) {
	leases, offset := testLeases(t)
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}, P0: true})
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	*offset = time.Minute
	syncRunner(t, leases, "a", SyncReport{Attempts: []AttemptReport{{ID: lease.ID, Generation: lease.Generation}}})

	*offset = time.Hour
	restarted := NewLeases(leases.store, leases.cfg)
	reconcileRunner(t, restarted, "a")
	checkAttempt(t, restarted, lease.ID, measures.StateOpen)
	*offset += 5*time.Minute - time.Millisecond
	reconcileRunner(t, restarted, "a")
	checkAttempt(t, restarted, lease.ID, measures.StateOpen)
	*offset += time.Millisecond
	reconcileRunner(t, restarted, "a")
	checkAttempt(t, restarted, lease.ID, measures.StateExpired)
}

func requireStoppedAndAcknowledged(t *testing.T, answer SyncAnswer, id string) {
	t.Helper()
	if !slices.Equal(answer.Stop, []string{id}) || !slices.Equal(answer.Acknowledged, []string{id}) || len(answer.Renewed) != 0 {
		t.Fatalf("answer = %+v, want stop and acknowledge %s", answer, id)
	}
}

func TestReportsMustMatchOwnerAndGeneration(t *testing.T) {
	leases, offset := testLeases(t)
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}})
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	before := attemptSnapshot(t, leases.store, lease.ID)
	*offset = time.Minute
	result := &AttemptResult{Outcome: measures.OutcomeDone, Body: json.RawMessage(`{"status":"done"}`)}
	for _, tc := range []struct {
		runner string
		report AttemptReport
	}{
		{"b", AttemptReport{ID: lease.ID, Generation: lease.Generation, Result: result}},
		{"b", AttemptReport{ID: lease.ID, Generation: lease.Generation}},
		{"a", AttemptReport{ID: lease.ID, Generation: lease.Generation + 1, Result: result}},
		{"a", AttemptReport{ID: "unknown", Generation: lease.Generation, Result: result}},
	} {
		answer := syncRunner(t, leases, tc.runner, SyncReport{Attempts: []AttemptReport{tc.report}})
		requireStoppedAndAcknowledged(t, answer, tc.report.ID)
	}
	assertAttemptSnapshot(t, leases.store, lease.ID, before)
	if _, err := leases.store.Attempt(t.Context(), "unknown"); !errors.Is(err, ErrUnknownAttempt) {
		t.Fatalf("report of unknown attempt changed store: %v", err)
	}
}

func TestResultsWaitForSettlement(t *testing.T) {
	leases, _ := testLeases(t)
	job := Job{Grant: Grant{WorkItem: "1", Role: "author"}}
	wantJob(t, leases, job)
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	report := SyncReport{Attempts: []AttemptReport{{
		ID:         lease.ID,
		Generation: lease.Generation,
		Result:     &AttemptResult{Outcome: measures.OutcomeDone},
	}}}

	wantJob(t, leases, job)
	answer := syncRunner(t, leases, "a", report)
	if len(answer.Acknowledged) != 0 || len(answer.Stop) != 0 || len(answer.Granted) != 0 {
		t.Fatalf("unapplied result caused an acknowledgement, stop or new dispatch: %+v", answer)
	}
	checkAttempt(t, leases, lease.ID, measures.StateEnded)

	wantJob(t, leases, job)
	if _, err := leases.store.SettleApplied(t.Context(), lease.ID); err != nil {
		t.Fatal(err)
	}
	answer = syncRunner(t, leases, "a", report)
	requireStoppedAndAcknowledged(t, answer, lease.ID)
	if len(answer.Granted) != 0 {
		t.Fatalf("settlement dispatched stale demand: %+v", answer.Granted)
	}
	wantJob(t, leases, job)
	if next := oneGrant(t, syncRunner(t, leases, "a", SyncReport{})); next.Generation != 2 {
		t.Fatalf("fresh scheduling decision granted generation %d, want 2", next.Generation)
	}
}

func TestReportAfterDeadlineIsFenced(t *testing.T) {
	leases, offset := testLeases(t)
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}, P0: true})
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	running := AttemptReport{ID: lease.ID, Generation: lease.Generation}

	// Let the heartbeat reach the API before the deadline wakeup runs.
	*offset = 5 * time.Minute
	answer := syncRunner(t, leases, "a", SyncReport{Attempts: []AttemptReport{running}})
	if !slices.Equal(answer.Stop, []string{lease.ID}) || len(answer.Renewed) != 0 || len(answer.Acknowledged) != 0 {
		t.Fatalf("expired running report got %+v, want only stop", answer)
	}
	checkAttempt(t, leases, lease.ID, measures.StateExpired)

	usage := map[string]agent.Tokens{"model": {Input: 19}}
	running.Result = &AttemptResult{Outcome: measures.OutcomeDone, Usage: usage, UsageSequence: 1}
	requireStoppedAndAcknowledged(t, syncRunner(t, leases, "a", SyncReport{Attempts: []AttemptReport{running}}), lease.ID)
	record := checkAttempt(t, leases, lease.ID, measures.StateSettled)
	if record.Settlement != measures.SettlementFenced || !maps.Equal(record.Usage, usage) || record.UsageSequence != 1 {
		t.Fatalf("late result = %+v, want fenced with usage", record)
	}
}

func TestReportWithoutResultIsAcknowledgedOnlyOnceSettled(t *testing.T) {
	leases, _ := testLeases(t)
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}})
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{}))
	report := SyncReport{Attempts: []AttemptReport{{ID: lease.ID, Generation: lease.Generation}}}
	if err := leases.RecordResult(t.Context(), "a", lease.ID, lease.Generation, AttemptResult{Outcome: measures.OutcomeDone}); err != nil {
		t.Fatal(err)
	}

	answer := syncRunner(t, leases, "a", report)
	if !slices.Equal(answer.Stop, []string{lease.ID}) || len(answer.Acknowledged) != 0 {
		t.Fatalf("report of an unsettled result got %+v, want only stop", answer)
	}
	if _, err := leases.store.SettleApplied(t.Context(), lease.ID); err != nil {
		t.Fatal(err)
	}
	requireStoppedAndAcknowledged(t, syncRunner(t, leases, "a", report), lease.ID)
}

func TestInvalidReleaseKeepsLastValidConfiguration(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	const base = "[commands]\ncheck = [\"check\"]\ntimeout = \"1m\"\n" +
		"[priority]\nfield = \"Priority\"\noptions = [\"p0\"]\n[labels]\ndesign = [\"design\"]\nspike = [\"spike\"]\nbug = [\"bug\"]\narea_prefix = \"area/\"\n" +
		"[scope]\nmilestone = \"next-release\"\n" +
		"[release]\nscheme = \"calendar\"\nbranch = \"release/{version}\"\nenvironment = \"release\"\nsoak = \"12h\"\n" +
		"[release.cut]\nworkflow = \".github/workflows/cut.yml\"\nref = \"main\"\ninputs = { version = \"{version}\" }\n" +
		"[release.publish]\nworkflow = \".github/workflows/release.yml\"\nretry_input = \"retry\"\ndecide_job = \"Decide\"\n"
	if err := store.RecordTarget([]byte(base), "c1"); err != nil {
		t.Fatal(err)
	}
	invalid := strings.Replace(base, ".github/workflows/cut.yml", "scripts/cut.yml", 1)
	if err := store.RecordTarget([]byte(invalid), "c2"); err == nil {
		t.Fatal("recorded a configuration with an invalid [release] table")
	}
	cfg, commit, ok := store.Target()
	if !ok || commit != "c1" || !cfg.ReleaseCycle() || cfg.Release.Soak.Duration != 12*time.Hour ||
		cfg.Release.Cut.Workflow != ".github/workflows/cut.yml" {
		t.Fatalf("Target = %+v at %q, want the release configuration of c1", cfg.Release, commit)
	}
}

func TestEnvironmentErrorHoldsLeasesOfItsSystem(t *testing.T) {
	leases, offset := testLeases(t)
	x86, arm := []string{"system/x86_64-linux"}, []string{"system/aarch64-linux"}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}})

	reply := syncRunner(t, leases, "a", SyncReport{Labels: x86, EnvironmentError: "the shell did not realise"})
	if len(reply.Granted) != 0 {
		t.Fatalf("the runner that reported the error was granted %+v", reply.Granted)
	}
	resource, err := leases.store.Get(t.Context(), Key{Kind: Runner, ID: "a"})
	var record runnerRecord
	if err != nil || json.Unmarshal(resource.Data, &record) != nil || record.EnvironmentError != "the shell did not realise" {
		t.Fatalf("runner record = %+v, error %v, want the environment error", record, err)
	}
	if reply := syncRunner(t, leases, "b", SyncReport{Labels: x86}); len(reply.Granted) != 0 {
		t.Fatalf("another runner of the held system was granted %+v", reply.Granted)
	}
	if reply := syncRunner(t, leases, "d", SyncReport{}); len(reply.Granted) != 1 {
		t.Fatalf("a runner with no system label was granted %+v, want the work", reply.Granted)
	}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "2", Role: "author"}})
	if got := oneGrant(t, syncRunner(t, leases, "c", SyncReport{Labels: arm})); got.WorkItem != "2" {
		t.Fatalf("another system's runner was granted %q, want work item 2", got.WorkItem)
	}

	// The hold ends when the reporter reports no error.
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "3", Role: "author"}})
	if got := oneGrant(t, syncRunner(t, leases, "a", SyncReport{Labels: x86})); got.WorkItem != "3" {
		t.Fatalf("after the error cleared its reporter was granted %q, want work item 3", got.WorkItem)
	}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "4", Role: "author"}})
	if got := oneGrant(t, syncRunner(t, leases, "b", SyncReport{Labels: x86})); got.WorkItem != "4" {
		t.Fatalf("after the error cleared another runner was granted %q, want work item 4", got.WorkItem)
	}

	// A runner that is lost no longer holds anything.
	syncRunner(t, leases, "a", SyncReport{Labels: x86, EnvironmentError: "again"})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "5", Role: "author"}})
	if reply := syncRunner(t, leases, "b", SyncReport{Labels: x86}); len(reply.Granted) != 0 {
		t.Fatalf("granted %+v while the error stood", reply.Granted)
	}
	*offset = time.Minute
	reconcileRunner(t, leases, "a")
	if got := oneGrant(t, syncRunner(t, leases, "b", SyncReport{Labels: x86})); got.WorkItem != "5" {
		t.Fatalf("with the reporter lost a runner was granted %q, want work item 5", got.WorkItem)
	}
}

func TestEnvironmentErrorDoesNotStopRenewalOrResults(t *testing.T) {
	leases, _ := testLeases(t)
	x86 := []string{"system/x86_64-linux"}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}})
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{Labels: x86}))
	answer := syncRunner(t, leases, "a", SyncReport{
		Labels:           x86,
		EnvironmentError: "broken",
		Attempts:         []AttemptReport{{ID: lease.ID, Generation: lease.Generation}},
	})
	if len(answer.Renewed) != 1 || len(answer.Stop) != 0 {
		t.Fatalf("answer = %+v, want the lease renewed", answer)
	}
	syncRunner(t, leases, "a", SyncReport{
		Labels:           x86,
		EnvironmentError: "broken",
		Attempts: []AttemptReport{{
			ID:         lease.ID,
			Generation: lease.Generation,
			Result:     &AttemptResult{Outcome: measures.OutcomeStopped, EnvironmentError: "broken"},
		}},
	})
	if got := checkAttempt(t, leases, lease.ID, measures.StateEnded); got.EnvironmentError != "broken" {
		t.Fatalf("attempt environment error = %q, want it recorded", got.EnvironmentError)
	}
}

func TestSyncAnswerCarriesTheCurrentEnvironmentAndTimeout(t *testing.T) {
	leases, _ := testLeases(t)
	if err := leases.store.RecordTarget([]byte("unknown = true\n"), "rejected"); err == nil {
		t.Fatal("invalid target configuration was accepted")
	}
	// A held system still learns the target's current settings.
	report := SyncReport{Labels: []string{"system/x86_64-linux"}, EnvironmentError: "broken"}
	answer := syncRunner(t, leases, "a", report)
	if answer.Environment == nil || answer.CommandTimeout != time.Minute || answer.ConfigCommit != "config" || answer.RejectedConfigCommit != "rejected" {
		t.Fatalf("answer = %+v, want the last valid settings and the rejected commit", answer)
	}
	// Every other reply stays as small as it was.
	if answer := syncRunner(t, leases, "b", SyncReport{Labels: report.Labels}); answer.Environment != nil || answer.CommandTimeout != 0 || answer.ConfigCommit != "" || answer.RejectedConfigCommit != "" {
		t.Fatalf("a runner with no environment error was sent settings: %+v", answer)
	}
	valid, err := os.ReadFile("../target/testdata/example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if err := leases.store.RecordTarget(valid, "accepted"); err != nil {
		t.Fatal(err)
	}
	if answer := syncRunner(t, leases, "a", report); answer.ConfigCommit != "accepted" || answer.RejectedConfigCommit != "" {
		t.Fatalf("answer = %+v, want the accepted settings with no rejection", answer)
	}
	if empty := NewLeases(openStore(t, filepath.Join(t.TempDir(), "store.db")), LeaseConfig{}); syncRunner(t, empty, "a", report).Environment != nil {
		t.Fatal("an answer carried an environment before any target was recorded")
	}
}

// Replacing or withdrawing one owner's demand must leave the other grantable.
func TestLeaseDemandHasAnOwner(t *testing.T) {
	for _, withdrawReview := range []bool{false, true} {
		t.Run(fmt.Sprintf("withdraw review %t", withdrawReview), func(t *testing.T) {
			leases, _ := testLeases(t)
			work := Job{Grant: Grant{WorkItem: "1", Role: "author"}}
			review := Job{Owner: Review, Grant: Grant{WorkItem: "1", Role: "reviewer"}}
			wantJob(t, leases, work)
			wantJob(t, leases, review)
			want := "reviewer"
			if withdrawReview {
				wantJob(t, leases, review)
				wantJob(t, leases, work)
				leases.WithdrawReview("1")
				want = "author"
			} else {
				leases.Withdraw("1")
			}
			if got := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{})); got.Role != want {
				t.Fatalf("granted %s, want %s", got.Role, want)
			}
		})
	}
}

// The one exception to the busy item fence is the checker's own ended reviewer.
// A re-report of that result must leave the checker demand in place.
func TestLeaseCheckerWithHeldReview(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		linked, another, ending, wantGrant bool
	}{
		{name: "held reviewer", linked: true, ending: true, wantGrant: true},
		{name: "missing reviewer link", ending: true},
		{name: "another ended attempt", linked: true, another: true, ending: true},
		{name: "reviewer still open", linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leases, _ := testLeases(t)
			ctx := t.Context()
			wantJob(t, leases, Job{Owner: Review, Grant: Grant{WorkItem: "1", Role: "reviewer"}})
			reviewer := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{}))
			body := &AttemptResult{Outcome: measures.OutcomeDone}
			report := AttemptReport{ID: reviewer.ID, Generation: reviewer.Generation}
			if tc.ending {
				report.Result = body
				syncRunner(t, leases, "worker", SyncReport{Attempts: []AttemptReport{report}})
			}
			job := Job{Owner: Review, Grant: Grant{WorkItem: "1", Role: "checker"}}
			if tc.linked {
				job.ReviewAttempt = reviewer.ID
			}
			wantJob(t, leases, job)
			if tc.another {
				other, err := leases.store.GrantAttempt(ctx, Grant{Runner: "other", WorkItem: "1", Role: "author"})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := leases.store.EndAttempt(ctx, other.ID, *body); err != nil {
					t.Fatal(err)
				}
				// Exercise the busy check at grant as well as at Want.
				wantJob(t, leases, job)
			}
			grants := syncRunner(t, leases, "worker", SyncReport{Attempts: []AttemptReport{report}}).Granted
			if tc.wantGrant {
				if len(grants) != 1 || grants[0].Role != "checker" {
					t.Fatalf("grants = %+v, want checker", grants)
				}
				if a := checkAttempt(t, leases, grants[0].ID, measures.StateOpen); a.ReviewAttempt != reviewer.ID {
					t.Fatalf("checker link = %q, want %q", a.ReviewAttempt, reviewer.ID)
				}
			} else if len(grants) != 0 {
				t.Fatalf("granted checker despite busy item: %+v", grants)
			}
		})
	}
}

// Reject skipping an avoided runner based on free slots, a lost runner, or
// an alternative unable to meet any of the journey's placement requirements.
func TestLeaseAvoidRunners(t *testing.T) {
	for _, tc := range []string{"eligible", "busy", "too-small", "wrong-label", "lost", "absent", "failed-nix", "unreported-total", "environment-held", "no-screening", "also-avoided"} {
		t.Run(tc, func(t *testing.T) {
			leases, offset := testLeases(t)
			report := SyncReport{
				Labels:                     []string{"images", "system/other"},
				SupportsScreenedWorldCalls: true,
				FreeSlots:                  map[string]int{"vm": 2},
				TotalSlots:                 map[string]int{"vm": 2},
			}
			avoid := []string{"r1"}
			switch tc {
			case "busy":
				report.FreeSlots = nil
				report.BuildQueued = true
			case "too-small":
				report.FreeSlots, report.TotalSlots = nil, map[string]int{"vm": 1}
			case "wrong-label":
				report.Labels = []string{"system/other"}
			case "failed-nix":
				report.FreeSlots, report.TotalSlots = nil, nil
			case "unreported-total":
				report.TotalSlots = nil
			case "environment-held":
				syncRunner(t, leases, "r3", SyncReport{Labels: []string{"system/other"}, EnvironmentError: "default shell failed"})
			case "no-screening":
				report.SupportsScreenedWorldCalls = false
			case "also-avoided":
				avoid = append(avoid, "r2")
			}
			if tc != "absent" {
				syncRunner(t, leases, "r2", report)
			}
			if tc == "lost" {
				*offset += 24 * time.Hour
				if _, err := leases.ReconcileRunner(t.Context(), Key{Kind: Runner, ID: "r2"}); err != nil {
					t.Fatal(err)
				}
			}

			wantJob(t, leases, Job{
				Grant:        Grant{WorkItem: "1", Role: "journey-runner"},
				JourneySetup: &target.UpSetup{Nodes: 2},
				Labels:       []string{"images"},
				Slots:        map[string]int{"vm": 2},
				Build:        true,
				AvoidRunners: avoid,
			})
			avoid[0] = "different-runner"
			capable := SyncReport{
				Labels:                     []string{"images", "system/local"},
				SupportsScreenedWorldCalls: true,
				FreeSlots:                  map[string]int{"vm": 2},
				TotalSlots:                 map[string]int{"vm": 2},
			}
			result := syncRunner(t, leases, "r1", capable)
			if tc == "eligible" || tc == "busy" {
				if len(result.Granted) != 0 {
					t.Fatalf("avoided runner got %+v", result.Granted)
				}
				oneGrant(t, syncRunner(t, leases, "r2", capable))
			} else {
				oneGrant(t, result)
			}
		})
	}
}

// Reject retaining the caller's setup, dropping a journey on resync, or
// replacing its harness label with the new configuration's labels.
func TestJourneyDemandResolvesAgainstCurrentConfiguration(t *testing.T) {
	leases, _ := testLeases(t)
	setup := target.UpSetup{Nodes: 2, Config: "one control plane"}
	job := Job{Grant: Grant{WorkItem: "1", Role: "journey-runner", Profile: "test/m/default"}}
	if err := leases.Want(job); err == nil {
		t.Fatal("accepted a journey without a setup")
	}
	job.JourneySetup = &setup
	wrongRole := job
	wrongRole.Role = "reviewer"
	if err := leases.Want(wrongRole); err == nil {
		t.Fatal("accepted a setup on a reviewer job")
	}
	wantJob(t, leases, job)
	setup.Nodes, setup.Config = 1, "changed"
	config := leaseTestTarget + `
[journeys]
up = ["bring-up"]
requires = ["images"]
timeout = "1m"
`
	if err := leases.store.RecordTarget([]byte(config), "updated"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		report SyncReport
	}{
		{"old labels", SyncReport{Labels: []string{"test"}, SupportsScreenedWorldCalls: true}},
		{"no harness", SyncReport{Labels: []string{"images"}, SupportsScreenedWorldCalls: true}},
		{"no screening", SyncReport{Labels: []string{"test", "images"}}},
	} {
		if grants := syncRunner(t, leases, tc.name, tc.report).Granted; len(grants) != 0 {
			t.Fatalf("%s runner got %+v", tc.name, grants)
		}
	}
	grant := oneGrant(t, syncRunner(t, leases, "capable", SyncReport{
		Labels:                     []string{"test", "images"},
		SupportsScreenedWorldCalls: true,
	}))
	if grant.ConfigCommit != "updated" || !slices.Equal(grant.Journeys.Up, []string{"bring-up"}) ||
		grant.JourneySetup == nil || *grant.JourneySetup != (target.UpSetup{Nodes: 2, Config: "one control plane"}) {
		t.Fatalf("journey grant = %+v, setup = %+v", grant, grant.JourneySetup)
	}
}
