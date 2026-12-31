package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
	"github.com/katl-dev/orchestrator/target"
)

const (
	washupFile    = "washup.md"
	washupDone    = `{"status":"done","drafts":[],"need":null}`
	washupStopped = `{"status":"stopped","drafts":null,"need":{"kind":"environment","missing":"Test command","blocks":null,"why":null,"issue":null,"commands":["test"],"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"scope":null,"steps":null}}`
)

var washupWork = controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}

// Reject both an off-by-one limit and reading the whole file before rejecting it.
func TestReadRegularFileLimit(t *testing.T) {
	const limit = target.MaxCommandDocumentBytes
	path := filepath.Join(t.TempDir(), "stdout")
	writeTestFile(t, path, "")
	if err := os.Truncate(path, limit); err != nil {
		t.Fatal(err)
	}
	if data, err := readRegularFileLimit(path, limit); err != nil || len(data) != limit {
		t.Fatalf("read at the limit: got %d bytes, error %v", len(data), err)
	}
	if err := os.Truncate(path, limit+1); err != nil {
		t.Fatal(err)
	}
	if data, err := readRegularFileLimit(path, limit); err == nil || !strings.Contains(err.Error(), "exceeds") || data != nil {
		t.Fatalf("read just above the limit: got %d bytes, error %v", len(data), err)
	}

	const size = 4 * limit
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	// A smaller read limit leaves room for allocation overhead under -race
	// while still detecting a read of the entire sparse file.
	const readLimit = 1 << 20
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	data, err := readRegularFileLimit(path, readLimit)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "exceeds") || data != nil {
		t.Fatalf("read of %d bytes: got %d bytes, error %v", size, len(data), err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > limit {
		t.Fatalf("read of %d bytes allocated %d bytes, want at most %d", size, allocated, limit)
	}
}

// A whitespace-only plan must fail collection before it can be uploaded.
func TestCollectFilesRejectsWhitespaceOnlyPlan(t *testing.T) {
	body := rolestest.Planner(map[string]any{
		"steps": []map[string]string{{"title": "Use the parser", "kind": "planned"}},
	})
	template, err := roles.Load("planner")
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{layout: diskLayout{root: t.TempDir()}}
	a := &attempt{lease: &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "a", WorkItem: "1"}}
	out := r.layout.outDir(a.lease.GetWorkItem(), a.lease.GetAttemptId())
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "plan.md"), []byte(" \n\t"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := r.collectFiles(a, template, []byte(body))
	var invalid *roles.Invalid
	if files != nil || !errors.As(err, &invalid) || len(invalid.Problems) != 1 || invalid.Problems[0].Path != "plan.md" {
		t.Fatalf("collectFiles = %v, %v, want no files and one problem for plan.md", files, err)
	}
}

// processUnits has no mounts. Map the output mount for a single attempt.
type readFileHarness struct {
	*fake.Harness
	runner                *Runner
	out                   string
	makeFiles             func(string) error
	breakSignIn           string
	readsUntilSignInBreak int
	specs                 []agent.Spec
	repairHarness         *fake.Harness
	noResume              bool
}

// testAttemptOutput is used during the first Prepare, which runs outside mu.
func testAttemptOutput(r *Runner) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, a := range r.attempts {
		return r.layout.outDir(a.lease.GetWorkItem(), id), nil
	}
	return "", errors.New("file test has no attempt")
}

func (h *readFileHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.specs = append(h.specs, spec)
	if h.out == "" {
		var err error
		h.out, err = testAttemptOutput(h.runner)
		if err != nil {
			return agent.Launch{}, err
		}
		if h.makeFiles != nil {
			if err := os.MkdirAll(h.out, 0o700); err != nil {
				return agent.Launch{}, err
			}
			if err := h.makeFiles(h.out); err != nil {
				return agent.Launch{}, err
			}
		}
	}
	spec.Dirs = slices.Clone(spec.Dirs)
	spec.Dirs[1].Path = h.out
	if len(h.specs) > 1 && h.repairHarness != nil {
		return h.repairHarness.Prepare(spec)
	}
	return h.Harness.Prepare(spec)
}

func (h *readFileHarness) Capabilities() agent.Capabilities {
	caps := h.Harness.Capabilities()
	caps.Resume = !h.noResume
	return caps
}

// Bypassing the collector would report a plan whose file was missing,
// oversized, or a symlink, or report success before the file reached the store.
func TestPlannerCollectsPlanBeforeReportingResult(t *testing.T) {
	const (
		name = "plan.md"
		plan = "## Use the parser\n\nReuse the existing code.\n"
	)
	body := rolestest.Planner(map[string]any{
		"steps": []map[string]string{{"title": "Use the parser", "kind": "planned"}},
		"paths": []string{"tests/new parser case.go", "flake.lock"},
	})
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		label string
		file  *string
		setup func(string) error
	}{
		{label: "valid", file: new(plan)},
		{label: "missing"},
		{label: "oversized", file: new(strings.Repeat("🌿", field.FileCap+1))},
		{
			label: "symlink",
			setup: func(out string) error {
				if err := os.WriteFile(filepath.Join(out, "other.md"), []byte(plan), 0o600); err != nil {
					return err
				}
				return os.Symlink("other.md", filepath.Join(out, name))
			},
		},
	} {
		t.Run(tc.label, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &holdRoundFiles{APIClient: sys.client}
			harness := &readFileHarness{
				Harness:   fake.New(bin, fileResultScript(t, body, name, tc.file)),
				makeFiles: tc.setup,
			}
			r := testRunner(t, runnerConfig(t, client, "a-token", harness))
			harness.runner = r
			sys.wantRole(t, washupWork, "planner")
			syncOnce(t, r)
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			if len(harness.specs) != 1 {
				t.Fatalf("planner prepared %d turns, want one", len(harness.specs))
			}
			if spec := harness.specs[0]; spec.Access != agent.ReadOnly || !spec.Web ||
				!strings.Contains(spec.Instructions, "Plan the issue in the brief.") {
				t.Fatalf("planner launch has access %q, web %t, instructions %q", spec.Access, spec.Web, spec.Instructions)
			}
			want := measures.OutcomeFailed
			if tc.label == "valid" {
				want = measures.OutcomeDone
				assertFileBeforeResult(t, sys, r, client, id, name, plan)
			} else {
				uploadOnce(t, r)
				syncOnce(t, r)
				files, err := sys.store.AttemptRoundFiles(t.Context(), id)
				if err != nil || len(files) != 0 {
					t.Fatalf("rejected plan uploaded %d rounds, error %v", len(files), err)
				}
			}
			if result := sys.check(t, id, measures.StateEnded); result.Outcome != want || string(result.Result) != body {
				t.Fatalf("planner reported %s with result %s, want %s with result %s", result.Outcome, result.Result, want, body)
			}
		})
	}
}

func (h *readFileHarness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	err := h.Harness.Decode(resume, stream, emit)
	if h.breakSignIn != "" {
		// After decoding, the turn event is screened before the result body.
		h.readsUntilSignInBreak = 2
	}
	return err
}

func (h *readFileHarness) SignInSecrets(path string, data []byte) ([]string, error) {
	if h.readsUntilSignInBreak == 0 {
		return h.Harness.SignInSecrets(path, data)
	}
	h.readsUntilSignInBreak--
	// The document's scan can finish with the data it read. Replace the sign-in
	// file with a directory so the later file scan fails even when run as root.
	if h.readsUntilSignInBreak == 0 {
		if err := os.Remove(h.breakSignIn); err != nil {
			return nil, err
		}
		if err := os.Mkdir(h.breakSignIn, 0o700); err != nil {
			return nil, err
		}
		h.breakSignIn = ""
	}
	return h.Harness.SignInSecrets(path, data)
}

func fileResultScript(t *testing.T, body, name string, file *string) []byte {
	t.Helper()
	script := resultScript(t, body)
	if file == nil {
		return script
	}
	return append(fileEvent(t, 1, name, *file), script...)
}

func withFileRepairSession(script []byte) []byte {
	return bytes.Replace(script, []byte(`{"Kind":"end","End":"done"}`),
		[]byte(`{"Kind":"end","End":"done","Resume":"repair"}`), 1)
}

func fileEvent(t *testing.T, dir int, name, contents string) []byte {
	t.Helper()
	event, err := json.Marshal(map[string]any{
		"Kind": "file",
		"File": map[string]any{"Dir": dir, "Path": name, "Contents": contents},
	})
	if err != nil {
		t.Fatal(err)
	}
	return append(event, '\n')
}

type holdRoundFiles struct {
	apiv1.APIClient
	hold    bool
	results int
}

func (c *holdRoundFiles) Upload(ctx context.Context, req *apiv1.UploadRequest, opts ...grpc.CallOption) (*apiv1.UploadResponse, error) {
	if c.hold && req.GetRoundFiles() != nil {
		return nil, status.Error(codes.Unavailable, "round files temporarily unavailable")
	}
	if req.GetResult() != nil {
		c.results++
	}
	return c.APIClient.Upload(ctx, req, opts...)
}

func (c *holdRoundFiles) Sync(ctx context.Context, req *apiv1.SyncRequest, opts ...grpc.CallOption) (*apiv1.SyncResponse, error) {
	for _, a := range req.GetAttempts() {
		if a.GetResult() != nil {
			c.results++
		}
	}
	return c.APIClient.Sync(ctx, req, opts...)
}

func assertFileBeforeResult(t *testing.T, sys *leaseTestSystem, r *Runner, client *holdRoundFiles, id, name, want string) {
	t.Helper()
	client.hold = true
	if err := r.upload(t.Context()); status.Code(err) != codes.Unavailable {
		t.Fatalf("upload without round file acknowledgement = %v, want unavailable", err)
	}
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	sys.check(t, id, measures.StateOpen)
	files, err := sys.store.AttemptRoundFiles(t.Context(), id)
	if err != nil || len(files) != 0 {
		t.Fatalf("stored files before acknowledgement = %v, error %v", files, err)
	}
	client.hold = false
	uploadOnce(t, r)
	sys.check(t, id, measures.StateOpen)
	files, err = sys.store.AttemptRoundFiles(t.Context(), id)
	if err != nil || len(files) != 1 || len(files[1]) != 1 || string(files[1][name]) != want {
		t.Fatalf("stored rounds = %d, round 1 files = %d, content matches = %t, error %v",
			len(files), len(files[1]), string(files[1][name]) == want, err)
	}
	syncOnce(t, r)
}

// Reject failing at the first invalid file, uploading it before repair,
// uploading a stopped original after repair, starting a fresh turn when resume
// is available, and rewriting lease inputs.
// Adoption must validate a repair's result even without the in-memory job.
func TestWashupRepairsResultFiles(t *testing.T) {
	bin := buildHarnessExecutable(t)
	const (
		report = "repaired report"
		brief  = "original washup brief"
		input  = "input.md"
	)
	for _, tc := range []struct {
		name      string
		link      bool
		noResume  bool
		restart   bool
		forbidden bool
	}{
		{name: "oversized"},
		{name: "symlink", link: true},
		{name: "fresh turn", noResume: true},
		{name: "adopt repair", restart: true},
		{name: "forbidden file", forbidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &holdRoundFiles{APIClient: sys.client}
			first := withFileRepairSession(fileResultScript(t, washupDone, washupFile, new(strings.Repeat("x", 30001))))
			second := fileResultScript(t, washupDone, washupFile, new(report))
			problem := "expected at most 30000 characters"
			harness := &readFileHarness{noResume: tc.noResume}
			if tc.link {
				first = withFileRepairSession(fileResultScript(t, washupDone, washupFile, nil))
				harness.makeFiles = func(out string) error {
					if err := os.WriteFile(filepath.Join(out, "sibling.md"), []byte("untouched"), 0o600); err != nil {
						return err
					}
					return os.Symlink("sibling.md", filepath.Join(out, washupFile))
				}
				second = append([]byte(`{"Kind":"file","File":{"Dir":1,"Path":"washup.md","Delete":true}}`+"\n"), second...)
				problem = "must be a regular file, not a link or special file"
			}
			if tc.forbidden {
				first = withFileRepairSession(fileResultScript(t, washupStopped, washupFile, new("report")))
				problem = "file must be absent when its condition does not hold"
			}
			first = append(fileEvent(t, 1, input, "edited input"), first...)
			harness.Harness = fake.New(bin, first).WithResume("repair", second)
			release := filepath.Join(t.TempDir(), "release")
			if tc.noResume {
				harness.repairHarness = fake.New(bin, second)
			}
			if tc.restart {
				harness.repairHarness = harness.WithPause(1, release)
			}
			cfg := runnerConfig(t, client, "a-token", harness)
			r := testRunner(t, cfg)
			harness.runner = r
			units := r.units.(*processUnits)
			r.units = &attemptStartObserver{
				units: units,
				beforeStart: func(id string) {
					if units.startCount(unitPrefix+id) == 1 {
						data, err := os.ReadFile(filepath.Join(r.layout.outDir(washupWork.ID, id), input))
						if err != nil || string(data) != "edited input" {
							t.Errorf("input at repair launch = %q, %v", data, err)
						}
					}
				},
			}
			if err := sys.leases.Want(controlplane.Job{
				Grant: controlplane.Grant{WorkItem: washupWork.ID, Role: "washup", Profile: testProfile, StartHead: testRepo(t).main},
				Slots: map[string]int{"agent": 1},
				Brief: brief,
				Files: map[string][]byte{input: []byte("lease input")},
			}); err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if err := r.sync(ctx); err != nil {
				t.Fatal(err)
			}
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			if onlyReport(t, r).GetResult() != nil || roundFileCount(t, r) != 0 {
				t.Fatal("invalid first turn was recorded")
			}
			if len(harness.specs) != 2 || !strings.Contains(harness.specs[1].Brief, washupFile+": "+problem) {
				t.Fatalf("repair brief missing file problem, got %v", harness.specs)
			}
			repair := harness.specs[1]
			if tc.noResume {
				if repair.Resume != nil || !strings.Contains(repair.Brief, brief) {
					t.Fatal("fresh turn omitted the original brief or requested resume")
				}
			} else if repair.Resume == nil || *repair.Resume != "repair" {
				t.Fatal("repair did not resume the first turn")
			}
			if err := r.upload(ctx); err != nil {
				t.Fatal(err)
			}
			sys.check(t, id, measures.StateOpen)
			if client.results != 0 {
				t.Fatal("first turn's result was uploaded")
			}
			if tc.restart {
				waitUntil(t, "repair unit to start", func() bool {
					state, err := units.state(ctx, unitPrefix+id)
					return err == nil && state.Active && units.startCount(unitPrefix+id) == 2
				})
				stop()
				waitForAttempts(t, r)
				r = testRunner(t, cfg)
				r.units = units
				if err := r.adopt(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(release, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			waitForAttempts(t, r)
			if roundFileCount(t, r) != 1 {
				t.Fatal("repair did not record exactly one file")
			}
			assertFileBeforeResult(t, sys, r, client, id, washupFile, report)
			result := sys.check(t, id, measures.StateEnded)
			if result.Outcome != measures.OutcomeDone || string(result.Result) != washupDone ||
				result.Usage["model-a"].Input != 26 || (!tc.restart && !result.UsageFinal) ||
				units.startCount(unitPrefix+id) != 2 || client.results != 1 {
				t.Fatalf("repaired result = %+v, starts = %d, result uploads = %d",
					result, units.startCount(unitPrefix+id), client.results)
			}
		})
	}
}

// Reject dropping the lease's candidates or capacity, failing at the first
// refusal, starting a fresh session, or accepting a still-invalid repair.
func TestReleasePlannerRepairsInvalidResult(t *testing.T) {
	bin := buildHarnessExecutable(t)
	const (
		first = `{"number":12,"reason":"Restore CI."}`
		next  = `{"number":13,"reason":"Verify the release."}`
		extra = `{"number":14,"reason":"Update the checks."}`
		draft = `{"key":"fix-ci-wait","kind":"task","title":"Fix the CI wait","body":"**Done when:** CI resumes after a retry.","workflow":null,"blocks":[13],"mode":"direct","reason":"The affected check is known."}`
	)
	plan := func(issues, drafts string) string {
		return `{"status":"plan","issues":[` + issues + `],"drafts":[` + drafts + `],"summary":"Restore reliable CI.","need":null}`
	}
	valid := plan(first+","+next, "")
	nonCandidate := strings.Replace(valid, `"number":13`, `"number":15`, 1)
	repeat := plan(first+","+first, "")
	stopped := strings.Replace(washupStopped, `"drafts":null`, `"issues":null,"drafts":null,"summary":null`, 1)
	for _, tc := range []struct {
		name, original, problem, repair string
		outcome                         measures.Outcome
		need                            string
	}{
		{name: "plan with drafts", original: plan(first+","+next, draft), outcome: measures.OutcomeDone},
		{name: "plan without drafts", original: valid, outcome: measures.OutcomeDone},
		{name: "stopped", original: stopped, outcome: measures.OutcomeStopped, need: "environment"},
		{name: "non-candidate", original: nonCandidate, problem: "issues[1].number: must name a release candidate", repair: valid, outcome: measures.OutcomeDone},
		{name: "repeat", original: repeat, problem: "issues[1].number: must not repeat", repair: valid, outcome: measures.OutcomeDone},
		{name: "over capacity", original: plan(first+","+next+","+extra, ""), problem: "issues: expected at most 2 planned issues", repair: valid, outcome: measures.OutcomeDone},
		{name: "second invalid result", original: nonCandidate, problem: "issues[1].number: must name a release candidate", repair: repeat, outcome: measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			firstScript := withFileRepairSession(resultScript(t, tc.original))
			harness := &readFileHarness{Harness: fake.New(bin, firstScript)}
			if tc.repair != "" {
				secondScript := withFileRepairSession(resultScript(t, tc.repair))
				harness.Harness = harness.WithResume("repair", secondScript)
			}
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
			harness.runner = r
			sys.wantRoleWithContext(t, washupWork, "release-planner", &controlplane.ResultContext{
				ReleaseCandidates: []int{12, 13, 14},
				ReleaseCapacity:   2,
				RequiredSection:   "Done when",
			})
			syncOnce(t, r)
			waitForAttempts(t, r)
			report := onlyReport(t, r)
			id := report.GetAttemptId()
			turns, wantBody := 1, tc.original
			if tc.repair != "" {
				if report.GetResult() != nil || len(harness.specs) != 2 {
					t.Fatalf("invalid first turn ended the attempt or prepared %d turns, want two", len(harness.specs))
				}
				repair := harness.specs[1]
				if repair.Resume == nil || *repair.Resume != "repair" || !strings.Contains(repair.Brief, tc.problem) {
					t.Fatalf("repair brief = %q, resume = %v, want %q and a resumed turn", repair.Brief, repair.Resume, tc.problem)
				}
				uploadOnce(t, r)
				sys.check(t, id, measures.StateOpen)
				waitForAttempts(t, r)
				turns, wantBody = 2, tc.repair
			}
			if starts := r.units.(*processUnits).startCount(unitPrefix + id); len(harness.specs) != turns || starts != turns {
				t.Fatalf("prepared %d turns and started %d, want %d of each", len(harness.specs), starts, turns)
			}
			if spec := harness.specs[0]; spec.Access != agent.ReadOnly || !spec.Web {
				t.Fatalf("release planner launch access = %q, web = %t, want read-only access and web", spec.Access, spec.Web)
			}
			uploadOnce(t, r)
			syncOnce(t, r)
			result := sys.check(t, id, measures.StateEnded)
			if result.Outcome != tc.outcome || result.Need != tc.need || string(result.Result) != wantBody {
				t.Fatalf("stored outcome = %s, need = %q, body = %s, want %s, %q, %s",
					result.Outcome, result.Need, result.Result, tc.outcome, tc.need, wantBody)
			}
		})
	}
}

// Reject losing the refusal fact in transit, granting spent without it, or
// ending the attempt before repair or offering more than one repair.
func TestJourneyJudgeRepairsSpentWithoutRefusal(t *testing.T) {
	bin := buildHarnessExecutable(t)
	refusal := &controlplane.ResultContext{Refusal: true}
	other := &controlplane.ResultContext{}
	verdict := func(answer string) string {
		return `{"judgements":[{"surprise":"1","answer":"` + answer + `","reason":"The log identifies the cause.","calls":[]}],"cause":null}`
	}
	for _, tc := range []struct {
		name, answer, repair string
		context              *controlplane.ResultContext
		outcome              measures.Outcome
	}{
		{name: "spent on refusal", answer: "spent", context: refusal, outcome: measures.OutcomeDone},
		{name: "corrected spent", answer: "spent", repair: "real", context: other, outcome: measures.OutcomeDone},
		{name: "repeated spent without context", answer: "spent", repair: "spent", outcome: measures.OutcomeFailed},
		{name: "real", answer: "real", context: other, outcome: measures.OutcomeDone},
		{name: "flake", answer: "flake", context: other, outcome: measures.OutcomeDone},
		{name: "environment", answer: "environment", context: other, outcome: measures.OutcomeDone},
		{name: "real on refusal", answer: "real", context: refusal, outcome: measures.OutcomeDone},
		{name: "flake on refusal", answer: "flake", context: refusal, outcome: measures.OutcomeDone},
		{name: "environment on refusal", answer: "environment", context: refusal, outcome: measures.OutcomeDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			firstScript := withFileRepairSession(resultScript(t, verdict(tc.answer)))
			harness := &readFileHarness{Harness: fake.New(bin, firstScript)}
			if tc.repair != "" {
				secondScript := withFileRepairSession(resultScript(t, verdict(tc.repair)))
				harness.Harness = harness.WithResume("repair", secondScript)
			}
			cfg := runnerConfig(t, sys.client, "a-token", harness)
			cfg.Root = servicesRoot(t)
			cfg.RuntimeRoot = t.TempDir()
			var err error
			cfg.Sandbox.Env, err = exec.LookPath("env")
			if err != nil {
				t.Fatal(err)
			}
			r := testRunner(t, cfg)
			r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
			harness.runner = r
			sys.wantRoleWithContext(t, washupWork, "journey-judge", tc.context)
			syncOnce(t, r)
			waitForAttempts(t, r)
			report := onlyReport(t, r)
			id := report.GetAttemptId()
			turns, wantAnswer := 1, tc.answer
			if tc.repair != "" {
				if report.GetResult() != nil || len(harness.specs) != 2 {
					t.Fatalf("invalid first turn ended the attempt or prepared %d turns, want two", len(harness.specs))
				}
				repair := harness.specs[1]
				const problem = "judgements[0].answer: spent is valid only when the judged run is a refusal"
				if repair.Resume == nil || *repair.Resume != "repair" || !strings.Contains(repair.Brief, problem) {
					t.Fatalf("repair brief = %q, resume = %v, want %q and a resumed turn", repair.Brief, repair.Resume, problem)
				}
				uploadOnce(t, r)
				sys.check(t, id, measures.StateOpen)
				waitForAttempts(t, r)
				turns, wantAnswer = 2, tc.repair
			}
			if starts := r.units.(*processUnits).startCount(unitPrefix + id); len(harness.specs) != turns || starts != turns {
				t.Fatalf("prepared %d turns and started %d, want %d of each", len(harness.specs), starts, turns)
			}
			uploadOnce(t, r)
			syncOnce(t, r)
			result := sys.check(t, id, measures.StateEnded)
			if result.Outcome != tc.outcome {
				t.Fatalf("stored outcome = %s, want %s", result.Outcome, tc.outcome)
			}
			if tc.outcome == measures.OutcomeDone && string(result.Result) != verdict(wantAnswer) {
				t.Fatalf("stored result = %s, want %s", result.Result, verdict(wantAnswer))
			}
		})
	}
}

// Reject accepting invalid finding locations, failing at the first refusal,
// or giving more than one repair turn to a result that stays invalid.
func TestReviewerRepairsInvalidResult(t *testing.T) {
	bin := buildHarnessExecutable(t)
	valid := reviewerBody("null")
	missing := strings.Replace(valid, "flake.lock", "missing.go", 1)
	for _, tc := range []struct {
		name, original, problem, repaired string
		outcome                           measures.Outcome
	}{
		{"missing file", missing, "findings[0].at: file is missing from the head or is empty", valid, measures.OutcomeDone},
		{"FIFO", strings.Replace(valid, "flake.lock", "pipe", 1), "findings[0].at: file is missing from the head or is empty", valid, measures.OutcomeDone},
		{"past end", strings.Replace(valid, `"line":1`, `"line":2`, 1), "findings[0].at: line 2 is past the end of the file", valid, measures.OutcomeDone},
		{"blank title", strings.Replace(valid, "Handle empty input", " ", 1), "findings[0].title: must not be blank", valid, measures.OutcomeDone},
		{"overflow", strings.Replace(valid, `"line":1`, `"line":99999999999999999999`, 1), "findings[0].at: line is out of range", valid, measures.OutcomeDone},
		{"second invalid result", missing, "findings[0].at", missing, measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			first := withFileRepairSession(resultScript(t, tc.original))
			second := withFileRepairSession(resultScript(t, tc.repaired))
			harness := &readFileHarness{Harness: fake.New(bin, first).WithResume("repair", second)}
			// The read-only launch is prepared before checkout. Pause decoding
			// to create the FIFO in the actual worktree before validation.
			gate, release := gateDecode(t, harness)
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", gate))
			harness.runner = r
			sys.wantRole(t, washupWork, "reviewer")
			if err := r.sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, gate.started)
			if tc.name == "FIFO" {
				checkout := r.layout.reviewCheckout(washupWork.ID, testRepo(t).main)
				info, err := os.Stat(checkout)
				if err != nil {
					t.Fatal(err)
				}
				mode := info.Mode().Perm()
				if err := os.Chmod(checkout, mode|0o200); err != nil {
					t.Fatal(err)
				}
				fifoErr := unix.Mkfifo(filepath.Join(checkout, "pipe"), 0o600)
				if err := errors.Join(fifoErr, os.Chmod(checkout, mode)); err != nil {
					t.Fatal(err)
				}
			}
			release()
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			if onlyReport(t, r).GetResult() != nil || len(harness.specs) != 2 {
				t.Fatalf("first invalid turn ended the attempt or did not prepare a repair, got %d prepared turns", len(harness.specs))
			}
			repair := harness.specs[1]
			if repair.Resume == nil || *repair.Resume != "repair" || !strings.Contains(repair.Brief, tc.problem) {
				t.Fatalf("repair brief = %q, resume = %v, want %q and a resumed turn", repair.Brief, repair.Resume, tc.problem)
			}
			uploadOnce(t, r)
			waitForAttempts(t, r)
			if starts := r.units.(*processUnits).startCount(unitPrefix + id); len(harness.specs) != 2 || starts != 2 {
				t.Fatalf("prepared %d turns and started %d, want two of each", len(harness.specs), starts)
			}
			if tc.outcome == measures.OutcomeFailed {
				// Restart after saving the refusal but before uploading it.
				r = testRunner(t, r.cfg)
				if err := r.adopt(t.Context()); err != nil {
					t.Fatal(err)
				}
				waitForAttempts(t, r)
				if err := r.sync(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			checkStoredReviewResult(t, sys, r, id, tc.repaired, tc.outcome)
			evidence, err := sys.store.AttemptEvidence(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			var reports []apitransport.TerminalReport
			var results, ends int
			for _, event := range evidence.Events {
				switch event.Kind {
				case agent.EventResult:
					results++
				case agent.EventEnd:
					ends++
				case apitransport.EventTerminal:
					var report apitransport.TerminalReport
					if err := json.Unmarshal(event.Data, &report); err != nil {
						t.Fatal(err)
					}
					reports = append(reports, report)
				}
				if bytes.Contains(event.Data, []byte("Resume")) || bytes.Contains(event.Data, []byte("scripted-session")) {
					t.Fatalf("private session data in evidence: %s", event.Data)
				}
			}
			if results != 2 || ends != 2 {
				t.Fatalf("evidence has %d results and %d ends, want two of each", results, ends)
			}
			if tc.outcome == measures.OutcomeFailed {
				if evidence.Cause != apitransport.CauseRefusal || len(reports) != 1 ||
					len(reports[0].Problems) != 1 || reports[0].Problems[0].Path != tc.problem {
					t.Fatalf("refusal evidence = %+v, reports = %+v", evidence, reports)
				}
			} else if len(reports) != 0 || evidence.Cause != "" {
				t.Fatalf("successful repair left terminal evidence: %+v", reports)
			}
		})
	}
}

// A triager must start a fresh repair turn even if its harness can resume.
func TestTriagerRepairsResultFileInFreshSession(t *testing.T) {
	const (
		original    = `{"action":"change","reason":"The first reading.","guidance":"Use the existing parser.","blocked_by":null,"release_dependants":null,"draft":null,"parts":null,"mode":null,"mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`
		body        = `{"action":"change","reason":"The requirements are clear.","guidance":"Use the existing parser.","blocked_by":null,"release_dependants":null,"draft":null,"parts":null,"mode":null,"mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`
		name        = "replacement.md"
		replacement = "**Done when:** The parser accepts the input.\n"
	)
	bin := buildHarnessExecutable(t)
	sys := startLeaseSystem(t)
	client := &holdRoundFiles{APIClient: sys.client}
	first := withFileRepairSession(fileResultScript(t, original, name, nil))
	second := fileResultScript(t, body, name, new(replacement))
	harness := &readFileHarness{
		Harness:       fake.New(bin, first).WithResume("repair", second),
		repairHarness: fake.New(bin, second),
	}
	r := testRunner(t, runnerConfig(t, client, "a-token", harness))
	harness.runner = r
	sys.wantRole(t, washupWork, "triager")
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	id := onlyReport(t, r).GetAttemptId()
	if len(harness.specs) != 2 {
		t.Fatalf("prepared %d turns, want two", len(harness.specs))
	}
	repair := harness.specs[1]
	if repair.Resume != nil || !strings.Contains(repair.Brief, "attempt brief") ||
		!strings.Contains(repair.Brief, name+": required file is missing") {
		t.Fatalf("triager repair did not start fresh with the original brief and problem: %q, resume %v", repair.Brief, repair.Resume)
	}
	uploadOnce(t, r)
	waitForAttempts(t, r)
	assertFileBeforeResult(t, sys, r, client, id, name, replacement)
	if result := sys.check(t, id, measures.StateEnded); result.Outcome != measures.OutcomeDone || string(result.Result) != body {
		t.Fatalf("triager repair outcome = %s, result = %s, want done and %s", result.Outcome, result.Result, body)
	}
}

// Reject unsafe opens, byte caps, and collection before validation and sign-in
// screening. The undeclared file also detects enumeration or scanning of /out.
func TestWashupCollectsOnlyValidDeclaredFiles(t *testing.T) {
	bin := buildHarnessExecutable(t)
	atCap := strings.Repeat("🌿", 30000)
	// The last status is the decoded choice; the first exercises document
	// screening while the template still requires a file and accepts the body.
	secretBody := `{"status":"` + signInFixtureValue + `",` + strings.TrimPrefix(washupDone, "{")
	for _, tc := range []struct {
		name        string
		body        string
		file        *string
		makeFiles   func(string) error
		breakSignIn bool
		outcome     measures.Outcome
		need        string
		matches     int64
		clean       bool
		repair      bool
		nonRoot     bool
	}{
		{
			name:    "character cap and undeclared file",
			body:    washupDone,
			file:    &atCap,
			outcome: measures.OutcomeDone,
			makeFiles: func(out string) error {
				return os.WriteFile(filepath.Join(out, "undeclared.md"), []byte(signInFixtureValue), 0o600)
			},
		},
		{name: "above character cap", body: washupDone, file: new(atCap + "🌿"), outcome: measures.OutcomeFailed, repair: true},
		{name: "missing required file", body: washupDone, outcome: measures.OutcomeFailed, repair: true},
		{
			name:    "unreadable file",
			body:    washupDone,
			outcome: measures.OutcomeFailed,
			nonRoot: true,
			makeFiles: func(out string) error {
				return os.WriteFile(filepath.Join(out, washupFile), []byte("report"), 0)
			},
		},
		{
			name:    "invalid UTF-8",
			body:    washupDone,
			outcome: measures.OutcomeFailed,
			repair:  true,
			makeFiles: func(out string) error {
				return os.WriteFile(filepath.Join(out, washupFile), []byte{0xff}, 0o600)
			},
		},
		{
			name:    "symlink inside output",
			body:    washupDone,
			outcome: measures.OutcomeFailed,
			repair:  true,
			makeFiles: func(out string) error {
				if err := os.WriteFile(filepath.Join(out, "sibling.md"), []byte("report"), 0o600); err != nil {
					return err
				}
				return os.Symlink("sibling.md", filepath.Join(out, washupFile))
			},
		},
		{
			name:    "FIFO",
			body:    washupDone,
			outcome: measures.OutcomeFailed,
			repair:  true,
			makeFiles: func(out string) error {
				return unix.Mkfifo(filepath.Join(out, washupFile), 0o600)
			},
		},
		{name: "invalid document", body: `{"status":"done"}`, file: new("report"), outcome: measures.OutcomeFailed, repair: true},
		{name: "stopped", body: washupStopped, outcome: measures.OutcomeStopped, need: "environment"},
		{name: "present when forbidden", body: washupStopped, file: new("report"), outcome: measures.OutcomeFailed, repair: true},
		{name: "sign-in in document", body: secretBody, file: new("report"), outcome: measures.OutcomeFailed, matches: 2, clean: true},
		{name: "raw sign-in in file", body: washupDone, file: new(signInFixtureValue), outcome: measures.OutcomeFailed, matches: 1},
		{name: "sign-in in oversized file", body: washupDone, file: new(signInFixtureValue + atCap), outcome: measures.OutcomeFailed, matches: 1},
		{
			name:    "base64 sign-in in file",
			body:    washupDone,
			file:    new(base64.StdEncoding.EncodeToString([]byte(signInFixtureValue))),
			outcome: measures.OutcomeFailed,
			matches: 1,
		},
		{name: "file scan error", body: washupDone, file: new("report"), breakSignIn: true, outcome: measures.OutcomeFailed},
		{name: "oversized file scan error", body: washupDone, file: new(atCap + "🌿"), breakSignIn: true, outcome: measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.nonRoot && os.Geteuid() == 0 {
				t.Skip("root can read files with mode 000")
			}
			sys := startLeaseSystem(t)
			client := &holdRoundFiles{APIClient: sys.client}
			script := withFileRepairSession(fileResultScript(t, tc.body, washupFile, tc.file))
			harness := &readFileHarness{
				Harness:   fake.New(bin, script).WithResume("repair", script).WithSignIn(signInFixturePath),
				makeFiles: tc.makeFiles,
			}
			cfg := runnerConfig(t, client, "a-token", harness)
			writeSignInFixture(t, cfg.Root, signInFixtureValue)
			r := testRunner(t, cfg)
			harness.runner = r
			if tc.breakSignIn {
				harness.breakSignIn = filepath.Join(r.layout.signIns("test"), ".test", "signin")
			}
			sys.wantRole(t, washupWork, "washup")
			if err := r.sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			turns := 1
			if tc.repair {
				if onlyReport(t, r).GetResult() != nil || roundFileCount(t, r) != 0 {
					t.Fatal("invalid first turn was recorded")
				}
				uploadOnce(t, r)
				waitForAttempts(t, r)
				turns = 2
			}
			if len(harness.specs) != turns || r.units.(*processUnits).startCount(unitPrefix+id) != turns {
				t.Fatalf("prepared %d turns, want %d", len(harness.specs), turns)
			}
			if count := requestOnce(t, r).GetCredentialMatches()[credentialResult]; count != tc.matches {
				t.Fatalf("sign-in matches = %d, want %d", count, tc.matches)
			}
			if tc.outcome == measures.OutcomeDone {
				assertFileBeforeResult(t, sys, r, client, id, washupFile, *tc.file)
			} else {
				if n := roundFileCount(t, r); n != 0 {
					t.Fatalf("outbox holds %d files, want none", n)
				}
				uploadOnce(t, r)
				syncOnce(t, r)
				files, err := sys.store.AttemptRoundFiles(t.Context(), id)
				if err != nil || len(files) != 0 {
					t.Fatalf("control plane holds %d rounds, want none (error %v)", len(files), err)
				}
			}
			result := sys.check(t, id, measures.StateEnded)
			wantBody := tc.body
			if tc.clean {
				wantBody = ""
			}
			if result.Outcome != tc.outcome || result.Need != tc.need || string(result.Result) != wantBody ||
				result.Usage["model-a"].Input != int64(13*turns) || !result.UsageFinal {
				t.Fatalf("outcome = %s, need = %q, body matches = %t, usage = %v (final %t)",
					result.Outcome, result.Need, string(result.Result) == wantBody, result.Usage, result.UsageFinal)
			}
		})
	}
}

// Adoption must collect without a prepared launch. If the end write failed
// after collection, recollecting must preserve the first copy in the outbox.
func TestWashupCollectionSurvivesRestart(t *testing.T) {
	bin := buildHarnessExecutable(t)
	const report = "first report"
	for _, tc := range []struct {
		name          string
		endWriteFails bool
	}{
		{"unit still running", false},
		{"files stored before end write failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &holdRoundFiles{APIClient: sys.client}
			release := filepath.Join(t.TempDir(), "release")
			harness := &readFileHarness{
				Harness: fake.New(bin, fileResultScript(t, washupDone, washupFile, new(report))).WithPause(pauseAfter+1, release),
			}
			cfg := runnerConfig(t, client, "a-token", harness)
			a := testRunner(t, cfg)
			harness.runner = a
			units := a.units.(*processUnits)
			sys.wantRole(t, washupWork, "washup")
			if tc.endWriteFails {
				if _, err := a.db.Exec(`CREATE TRIGGER refuse_end BEFORE UPDATE ON attempts
					WHEN NEW.phase = 'ended' BEGIN SELECT RAISE(ABORT, 'end refused'); END`); err != nil {
					t.Fatal(err)
				}
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if err := a.sync(ctx); err != nil {
				t.Fatal(err)
			}
			id := onlyReport(t, a).GetAttemptId()
			waitUntil(t, "washup unit to start", func() bool {
				state, err := units.state(ctx, unitPrefix+id)
				return err == nil && state.Active
			})
			releaseUnit := func() {
				t.Helper()
				if err := os.WriteFile(release, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.endWriteFails {
				releaseUnit()
				if err := waitFor(t, a.failures); !strings.Contains(err.Error(), "end refused") {
					t.Fatalf("watcher error = %v, want refused end write", err)
				}
				if n := roundFileCount(t, a); n != 1 {
					t.Fatalf("outbox has %d files after failed end write, want one", n)
				}
				if _, err := a.db.Exec("DROP TRIGGER refuse_end"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(a.layout.outDir(washupWork.ID, id), washupFile), []byte("second report"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stop()
			waitForAttempts(t, a)
			b := testRunner(t, cfg)
			b.units = units
			if err := b.adopt(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !tc.endWriteFails {
				releaseUnit()
			}
			waitForAttempts(t, b)
			if n := roundFileCount(t, b); n != 1 {
				t.Fatalf("outbox has %d files after restart, want one", n)
			}
			assertFileBeforeResult(t, sys, b, client, id, washupFile, report)
			result := sys.check(t, id, measures.StateEnded)
			if result.Outcome != measures.OutcomeDone || string(result.Result) != washupDone || units.startCount(unitPrefix+id) != 1 {
				t.Fatal("adopted washup did not finish with the original result and a single launch")
			}
		})
	}
}

// The lease request distinguishes the two spec-only responses from a plan.
// A plan file must still accompany a plan that discovers an operator route.
func TestPlannerWorkflowLeaseRequests(t *testing.T) {
	const workflow = `{"start":"A running system","commands":"tool status","progress":"Status appears","errors":"Retry an unavailable system","end":"Status is visible"}`
	const journey = `{"goal":"See status","nodes":"1","config":"One system","before":null,"steps":["Request status"],"expect":["Status appears"],"try":["Repeat","Reboot"],"mode":"full"}`
	plan := rolestest.Planner(map[string]any{
		"steps":    []map[string]string{{"title": "Fix status", "kind": "planned"}},
		"workflow": json.RawMessage(workflow),
		"journey":  json.RawMessage(journey),
	})
	workflowOnly := rolestest.Planner(map[string]any{
		"status":   "workflow",
		"steps":    nil,
		"risk":     nil,
		"workflow": json.RawMessage(workflow),
	})
	journeyOnly := rolestest.Planner(map[string]any{
		"status":  "journey",
		"steps":   nil,
		"risk":    nil,
		"journey": json.RawMessage(journey),
	})
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name, body, request string
		file                *string
		marked              bool
		outcome             measures.Outcome
	}{
		{"plan discovery", plan, "plan", new("## Fix status\n"), false, measures.OutcomeDone},
		{"marked missing workflow", strings.Replace(plan, workflow, "null", 1), "plan", new("## Fix status\n"), true, measures.OutcomeFailed},
		{"workflow only", workflowOnly, "workflow", nil, true, measures.OutcomeDone},
		{"workflow with plan file", workflowOnly, "workflow", new("Stray plan"), true, measures.OutcomeFailed},
		{"workflow for ordinary plan", workflowOnly, "plan", nil, true, measures.OutcomeFailed},
		{"journey only", journeyOnly, "journey", nil, true, measures.OutcomeDone},
		{"journey for workflow request", journeyOnly, "workflow", nil, true, measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			h := &readFileHarness{Harness: fake.New(bin, fileResultScript(t, tc.body, "plan.md", tc.file))}
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", h))
			h.runner = r
			sys.wantRoleWithContext(t, washupWork, "planner", &controlplane.ResultContext{
				RequestKind:    tc.request,
				MarkConfigured: true,
				Marked:         tc.marked,
			})
			syncOnce(t, r)
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			checkStoredReviewResult(t, sys, r, id, tc.body, tc.outcome)
			files, err := sys.store.AttemptRoundFiles(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.outcome == measures.OutcomeDone && tc.file != nil {
				want = 1
			}
			if len(files) != want {
				t.Fatalf("recorded %d rounds, want %d", len(files), want)
			}
		})
	}
}

const validDiagnosisResult = `{"action":"retry","cause":"The input was corrected.","evidence":"The recorded check now passes.","guidance":"Use the corrected input.","blocked_by":null,"draft":null,"mode":null,"mode_reason":null,"affected_attempts":null,"component":null,"fix_link":null,"statement":null}`

// Even a resumable harness gets a fresh ask repair with the original
// evidence. An answer refused twice must end the grant without a third turn.
func TestDiagnoserFreshRepair(t *testing.T) {
	bin := buildHarnessExecutable(t)
	t.Run("diagnoser", func(t *testing.T) {
		invalid := strings.Replace(validDiagnosisResult, `"The recorded check now passes."`, "null", 1)
		testFreshAskRepair(t, bin, "diagnoser", validDiagnosisResult, invalid, "evidence: must be non-null", measures.StateEnded)
	})
	t.Run(roles.DecisionRole, func(t *testing.T) {
		const valid = `{"answers":[{"item":"1","answer":"continue","reason":"The checks passed."}]}`
		invalid := strings.Replace(valid, `"The checks passed."`, `" "`, 1)
		testFreshAskRepair(t, bin, roles.DecisionRole, valid, invalid, "answers[0].reason: must not be blank", measures.StateSettled)
	})
}

func testFreshAskRepair(t *testing.T, bin, role, valid, invalid, complaint string, state measures.State) {
	t.Helper()
	for _, tc := range []struct {
		name    string
		second  string
		session bool
		outcome measures.Outcome
	}{
		{"corrected", valid, true, measures.OutcomeDone},
		{"no session reference", valid, false, measures.OutcomeDone},
		{"second refusal", invalid, true, measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			first := resultScript(t, invalid)
			if tc.session {
				first = withFileRepairSession(first)
			}
			second := withFileRepairSession(resultScript(t, tc.second))
			harness := &readFileHarness{
				Harness:       fake.New(bin, first).WithResume("repair", second),
				repairHarness: fake.New(bin, second),
			}
			r := testRunner(t, runnerConfig(t, sys.client, "a-token", harness))
			harness.runner = r
			sys.wantRole(t, washupWork, role)
			if err := r.sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			if onlyReport(t, r).GetResult() != nil || len(harness.specs) != 2 {
				t.Fatalf("first invalid answer ended the attempt or prepared %d turns", len(harness.specs))
			}
			repair := harness.specs[1]
			if !strings.Contains(repair.Brief, "attempt brief") ||
				!strings.Contains(repair.Brief, complaint) {
				t.Fatalf("repair lacks original brief or validation complaint: %q", repair.Brief)
			}
			for _, spec := range harness.specs {
				if spec.Resume != nil || spec.Web || spec.Access != agent.ReadOnly ||
					spec.Dirs[0].Access != agent.ReadOnly || spec.RunnerCommands {
					t.Fatalf("ask granted unexpected access or session: %+v", spec)
				}
			}
			uploadOnce(t, r)
			waitForAttempts(t, r)
			if starts := r.units.(*processUnits).startCount(unitPrefix + id); len(harness.specs) != 2 || starts != 2 {
				t.Fatalf("prepared %d turns and started %d, want two of each", len(harness.specs), starts)
			}
			uploadOnce(t, r)
			syncOnce(t, r)
			record := sys.check(t, id, state)
			if record.Outcome != tc.outcome || string(record.Result) != tc.second {
				t.Fatalf("stored result = %s %s, want %s %s", record.Outcome, record.Result, tc.outcome, tc.second)
			}
			pushes, err := sys.store.Pushes(t.Context(), id)
			if err != nil || len(pushes) != 0 || record.WritesBranch || record.Session != "" {
				t.Fatalf("ask acquired a branch write or session: pushes %v, error %v, writes branch %t, session %q",
					pushes, err, record.WritesBranch, record.Session)
			}
		})
	}
}

type diagnosisRestartHarness struct {
	*fake.Harness
	repair *fake.Harness
	brief  string
}

func (h diagnosisRestartHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	adapter := h.Harness
	if spec.Brief != h.brief {
		adapter = h.repair
	}
	launch, err := adapter.Prepare(spec)
	if err != nil {
		return launch, err
	}
	brief, err := json.Marshal(spec.Brief)
	if err != nil {
		return launch, err
	}
	// Pass the brief on stdin as an extra field. Playback ignores it.
	launch.Stdin = bytes.Replace(launch.Stdin, []byte("{"), []byte(`{"Brief":`+string(brief)+`,`), 1)
	return launch, nil
}

// Reject losing the repair on either restart, restarting from the first brief
// while parked, truncating stderr, and launching a third turn after refusal.
func TestDiagnoserRepairSurvivesRestart(t *testing.T) {
	const brief = "Use the recorded check to diagnose the issue."
	invalid := strings.Replace(validDiagnosisResult, `"The recorded check now passes."`, "null", 1)
	problem := &roles.Invalid{Problems: []roles.Problem{{Path: "evidence", Message: "must be non-null"}}}
	wantBrief := brief + "\n\n" + problem.RepairBrief()
	bin := buildHarnessExecutable(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		parked   bool
		inRepair bool
	}{
		{name: "first turn"},
		{name: "parked repair", parked: true},
		{name: "repair turn", inRepair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			firstRelease, repairRelease := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "repair")
			body, outcome := validDiagnosisResult, measures.OutcomeDone
			if tc.inRepair {
				body, outcome = invalid, measures.OutcomeFailed
			}
			first := resultScript(t, invalid)
			if !tc.parked {
				first = withFileRepairSession(first)
			}
			second := withFileRepairSession(resultScript(t, body))
			harness := diagnosisRestartHarness{
				Harness: fake.New(bin, first).WithPause(pauseAfter, firstRelease),
				repair:  fake.New(bin, second).WithResume("repair", second).WithPause(pauseAfter, repairRelease),
				brief:   brief,
			}
			cfg := runnerConfig(t, sys.client, "a-token", stderrHarness{Harness: harness, bash: bash})
			r := testRunner(t, cfg)
			units := r.units.(*processUnits)
			if err := sys.leases.Want(controlplane.Job{
				Grant: controlplane.Grant{WorkItem: washupWork.ID, Role: "diagnoser", Profile: testProfile, StartHead: testRepo(t).main},
				Slots: map[string]int{"agent": 1},
				Brief: brief,
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			if err := r.sync(ctx); err != nil {
				t.Fatal(err)
			}
			id := onlyReport(t, r).GetAttemptId()
			unit := unitPrefix + id
			logPath := r.layout.reports(washupWork.ID, id).log
			waitUntil(t, "first turn to write stderr", func() bool {
				data, err := os.ReadFile(logPath)
				return err == nil && string(data) == fixtureLog
			})
			uploadOnce(t, r)
			restart := func() {
				t.Helper()
				cancel()
				waitForAttempts(t, r)
				if err := r.db.Close(); err != nil {
					t.Fatal(err)
				}
				r = testRunner(t, cfg)
				r.units = units
				ctx, cancel = context.WithCancel(t.Context())
				t.Cleanup(cancel)
				if err := r.adopt(ctx); err != nil {
					t.Fatal(err)
				}
			}
			restart()
			writeTestFile(t, firstRelease, "release")
			waitForAttempts(t, r)
			if starts := units.startCount(unit); starts != 1 || onlyReport(t, r).GetResult() != nil {
				t.Fatalf("first turn ended without a pending repair, starts = %d", starts)
			}
			if tc.parked {
				// The first turn's final events are still unacknowledged here.
				restart()
				waitForAttempts(t, r)
			}
			if err := r.upload(ctx); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "repair unit to start", func() bool {
				state, err := units.state(t.Context(), unit)
				return err == nil && state.Active && units.startCount(unit) == 2
			})
			var launch struct{ Brief string }
			if err := json.NewDecoder(bytes.NewReader(units.stdin(unit))).Decode(&launch); err != nil {
				t.Fatal(err)
			}
			if launch.Brief != wantBrief || slices.Contains(units.spec(unit).Argv, "-resume") {
				t.Fatalf("repair did not start fresh with the expected brief: %q", launch.Brief)
			}
			if tc.inRepair {
				restart()
			}
			writeTestFile(t, repairRelease, "release")
			waitForAttempts(t, r)
			checkStoredReviewResult(t, sys, r, id, body, outcome)
			if starts := units.startCount(unit); starts != 2 {
				t.Fatalf("got %d units under the diagnosis grant, want two", starts)
			}
			if record := sys.check(t, id, measures.StateEnded); record.Usage["model-a"].Input != 26 {
				t.Fatalf("usage lost across repair: %+v", record.Usage)
			}
			wantLog := fixtureLog + fixtureLog
			if data, err := os.ReadFile(logPath); err != nil || string(data) != wantLog {
				t.Fatalf("local log = %q, want %q (error %v)", data, wantLog, err)
			}
			if data, err := sys.store.AttemptLog(t.Context(), id); err != nil || string(data) != wantLog {
				t.Fatalf("uploaded log = %q, want %q (error %v)", data, wantLog, err)
			}
		})
	}
}

// A refused field name can itself contain a credential. The cause and
// sequence survive withholding both the original answer and the complaint.
func TestRefusalEvidenceScreensCredential(t *testing.T) {
	body, err := json.Marshal(map[string]any{"status": "done", signInFixtureValue: true})
	if err != nil {
		t.Fatal(err)
	}
	h := fake.New(buildHarnessExecutable(t), resultScript(t, string(body))).WithSignIn(signInFixturePath)
	sys := startLeaseSystem(t)
	cfg := runnerConfig(t, sys.client, "a-token", h)
	writeSignInFixture(t, cfg.Root, signInFixtureValue)
	r := testRunner(t, cfg)
	if _, err := r.db.Exec(`CREATE TRIGGER interrupt_terminal BEFORE INSERT ON runner_events
		WHEN NEW.kind = 'terminal' BEGIN SELECT RAISE(ABORT, 'interrupted before settlement'); END`); err != nil {
		t.Fatal(err)
	}
	sys.wantRole(t, washupWork, "reviewer")
	if err := r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	id := onlyReport(t, r).GetAttemptId()
	select {
	case err := <-r.failures:
		if !strings.Contains(err.Error(), "interrupted before settlement") {
			t.Fatal(err)
		}
	default:
		t.Fatal("expected interruption before settlement")
	}
	if r.attempts[id].phase != started {
		t.Fatal("attempt settled before restart")
	}
	if _, err := r.db.Exec("DROP TRIGGER interrupt_terminal"); err != nil {
		t.Fatal(err)
	}
	// Rotate the credential after the omission marker is durable and
	// before the restarted runner can validate the replayed answer.
	writeSignInFixture(t, cfg.Root, "different-credential-after-restart")
	r = testRunner(t, cfg)
	if err := r.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	select {
	case err := <-r.failures:
		t.Fatal(err)
	default:
	}
	syncOnce(t, r)
	syncOnce(t, r)
	record := sys.check(t, id, measures.StateEnded)
	if record.Outcome != measures.OutcomeFailed || len(record.Result) != 0 {
		t.Fatalf("settled withheld answer has outcome %q and %d result bytes", record.Outcome, len(record.Result))
	}
	evidence, err := sys.store.AttemptEvidence(t.Context(), id)
	if err != nil || evidence.Cause != apitransport.CauseRefusal {
		t.Fatalf("refusal evidence = %+v, %v", evidence, err)
	}
	var redactedResult, redactedRefusal bool
	for _, event := range evidence.Events {
		if bytes.Contains(event.Data, []byte(signInFixtureValue)) {
			t.Fatal("credential in diagnostic evidence")
		}
		if event.Kind == agent.EventResult {
			redactedResult = bytes.Contains(event.Data, []byte("Redacted"))
		}
		if event.Kind == apitransport.EventTerminal {
			redactedRefusal = bytes.Contains(event.Data, []byte("Redacted")) &&
				!bytes.Contains(event.Data, []byte("problems"))
		}
	}
	if !redactedResult || !redactedRefusal {
		t.Fatal("missing withheld evidence markers")
	}
}

// Both forms of omission must retain a valid cause for the upload endpoint.
func TestTerminalEventOmissionRetainsCause(t *testing.T) {
	r := &Runner{credentialMatches: make(map[string]int64)}
	a := &attempt{signIn: attemptSignIn{values: map[string]struct{}{signInFixtureValue: {}}}}
	for _, tc := range []struct {
		name, complaint string
		omission        apitransport.EventOmission
	}{
		{"credential", signInFixtureValue, apitransport.EventOmission{Redacted: apitransport.RedactedCredential}},
		{"oversized", strings.Repeat("x", maxEventData), apitransport.EventOmission{Truncated: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(apitransport.TerminalReport{
				Cause:    apitransport.CauseRefusal,
				Problems: []apitransport.ValidationProblem{{Path: "status", Message: tc.complaint}},
			})
			if err != nil {
				t.Fatal(err)
			}
			data, withheld, err := r.eventData(a, apitransport.EventTerminal, data, apitransport.CauseRefusal)
			if err != nil {
				t.Fatal(err)
			}
			var report apitransport.TerminalReport
			err = json.Unmarshal(data, &report)
			if err != nil || report.Cause != apitransport.CauseRefusal || report.EventOmission != tc.omission ||
				len(report.Problems) != 0 || withheld != (tc.omission.Redacted != "") {
				t.Fatalf("terminal omission has cause %q, marker %+v, %d problems, withheld %t, error %v",
					report.Cause, report.EventOmission, len(report.Problems), withheld, err)
			}
		})
	}
}
