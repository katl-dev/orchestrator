package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

const (
	deliveryBrief  = "Change the tested file."
	deliveryCommit = "Update the tested file"
	deliveryBody   = "Exercise the complete delivery loop."
)

var passingCheck = `{"status":"pass","summary":"green","failures":[]}` + "\n"

func failureReport(omitted int, names ...string) string {
	var failures []map[string]string
	for _, name := range names {
		failures = append(failures, map[string]string{"name": name, "message": "failed"})
	}
	data, _ := json.Marshal(map[string]any{"status": "fail", "summary": "red", "omitted": omitted, "failures": failures})
	return string(data) + "\n"
}

func workerScript(body, report string, passed bool, session string, input int) []byte {
	var script bytes.Buffer
	enc := json.NewEncoder(&script)
	write := func(path, contents string) {
		_ = enc.Encode(map[string]any{
			"Kind": "file",
			"File": map[string]any{"Dir": 0, "Path": path, "Contents": contents},
		})
	}
	write("check-data", report)
	if passed {
		write("passed", "yes\n")
	}
	_ = enc.Encode(map[string]any{"Kind": "usage", "UsageDelta": map[string]int{"Input": input}})
	_ = enc.Encode(map[string]any{
		"Kind": "result",
		"Result": map[string]any{
			"status":     "done",
			"summary":    "Update the tested file.",
			"commit":     map[string]string{"subject": deliveryCommit, "body": body},
			"risks":      []string{},
			"decisions":  []any{},
			"follow_ups": []any{},
			"need":       nil,
			"met":        nil,
			"workflow":   nil,
			"journey":    nil,
		},
	})
	end := map[string]any{"Kind": "end", "End": "done"}
	if session != "" {
		end["Resume"] = session
	}
	_ = enc.Encode(end)
	return script.Bytes()
}

// deliveryHarness maps the sandbox work mount for the fake executable because
// processUnits runs it without namespaces. It records the original briefs.
type deliveryHarness struct {
	agent.Harness
	runner       *Runner
	worktree     string
	out          string
	briefs       []string
	instructions []string
	decoded      []agent.Session
	resumes      []agent.Session
}

func (h *deliveryHarness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	if resume != nil {
		h.decoded = append(h.decoded, *resume)
	}
	return h.Harness.Decode(resume, stream, emit)
}

func (h *deliveryHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.briefs = append(h.briefs, spec.Brief)
	if spec.Resume != nil {
		h.resumes = append(h.resumes, *spec.Resume)
	}
	h.instructions = append(h.instructions, spec.Instructions)
	if h.out == "" {
		var err error
		h.out, err = testAttemptOutput(h.runner)
		if err != nil {
			return agent.Launch{}, err
		}
	}
	spec.Dirs = slices.Clone(spec.Dirs)
	spec.Dirs[0].Path = h.worktree
	spec.Dirs[1].Path = h.out
	return h.Harness.Prepare(spec)
}

func (h *deliveryHarness) SignInSecrets(path string, data []byte) ([]string, error) {
	return h.Harness.(agent.SignInReader).SignInSecrets(path, data)
}

type deliveryFixture struct {
	p       *pushRepo
	sys     *leaseTestSystem
	branch  *fakeBranch
	harness *deliveryHarness
}

const checkEditedFile = `printf 'check stderr\n' >&2
cat check-data
test -f passed`

type deliveryTestOptions struct {
	role            string
	resultContext   *controlplane.ResultContext
	brief           string
	resume          string
	resumeBrief     string
	prepare         string
	fix             string
	refresh         string
	advanceHead     bool
	baseFiles       map[string]string
	targetConfig    string
	files           map[string][]byte
	configure       func(*Config)
	configureRunner func(*Runner)
	afterGrant      func(*Runner, string)
}

func startDelivery(t *testing.T, harness agent.Harness, rounds int, check, flakes string, options ...deliveryTestOptions) deliveryFixture {
	t.Helper()
	var settings deliveryTestOptions
	if len(options) != 0 {
		settings = options[0]
	}
	if settings.role == "" {
		settings.role = "implementer"
	}
	if settings.brief == "" {
		settings.brief = deliveryBrief
	}
	if settings.targetConfig != "" {
		repo := testRepo(t)
		if err := os.MkdirAll(filepath.Join(repo.source, filepath.Dir(target.ConfigPath)), 0o755); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{target.ConfigPath: settings.targetConfig}
		for name, contents := range settings.baseFiles {
			files[name] = contents
		}
		repo.commit(t, "main", files)
		settings.baseFiles = nil
	}
	sys := startLeaseSystem(t)
	h := &deliveryHarness{Harness: harness}
	p := newPushRepo(t, func(cfg *Config) {
		*cfg = runnerConfig(t, sys.client, "a-token", h)
		if settings.configure != nil {
			settings.configure(cfg)
		}
		if flakes != "" {
			repo := testRepo(t)
			_ = repo.commit(t, "main", map[string]string{"flakes.txt": flakes})
		}
	})
	if settings.advanceHead {
		_ = testRepo(t).commit(t, "main", map[string]string{"intervening": "other runner\n"})
	}
	if len(settings.baseFiles) != 0 {
		_ = testRepo(t).commit(t, "main", settings.baseFiles)
	}
	if settings.configureRunner != nil {
		settings.configureRunner(p.r)
	}
	h.worktree = p.worktree
	h.runner = p.r
	p.start = strings.TrimSpace(fixtureGit(t, p.remote, "rev-parse", "main"))
	fix := `printf 'fix\n' >> ignored/order; ` + settings.fix + `; exit 1`
	if settings.fix == "" {
		fix = `printf 'fix\n' >> ignored/order; exit 1`
	}
	cfg := fmt.Sprintf(`
[commands]
prepare = ["/bin/sh", "-c", %q]
context = ["/bin/sh", "-c", %q]
refresh = ["/bin/sh", "-c", %q]
fix = [["/bin/sh", "-c", %q]]
focused = ["./node_modules/@scope/tool/bin/check", "--label", "two words", "", "quote \"$'\nline"]
check = ["/bin/sh", "-c", %q]
timeout = "10s"
[environment]
shell = "default"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[check]
flakes = "flakes.txt"
`,
		`printf 'prepare\n' > ignored-order; mkdir -p ignored; mv ignored-order ignored/order`+"\n"+settings.prepare,
		`IFS= read -r request || :; test "$request" = '{"paths":[]}' || exit 2
printf 'context\n' >> ignored/order
printf '%s\n' '{"files":[{"path":"flake.nix","reason":"dependency"},{"path":"absent","reason":"test"},{"path":"ignored/order","reason":"test"}]}'`,
		"printf 'refresh\\n' >> ignored/order\n"+settings.refresh, fix, check)
	if settings.targetConfig != "" {
		cfg = settings.targetConfig
	}
	if err := sys.store.RecordTarget([]byte(cfg), p.start); err != nil {
		t.Fatal(err)
	}
	branch := &fakeBranch{head: p.start}
	step := controlplane.NewBranchStep(sys.store, branch, func(context.Context, string, string) error { return nil })
	controller, err := controlplane.NewController(sys.store, controlplane.WorkItem, time.Minute, step)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		controller.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		waitFor(t, done)
	})
	if err := sys.leases.Want(controlplane.Job{
		Grant:         controlplane.Grant{WorkItem: "1", Role: settings.role, Profile: testProfile, WritesBranch: true, Branch: "wi-1", StartHead: p.start},
		Slots:         map[string]int{"agent": 1},
		Brief:         settings.brief,
		P0:            true,
		Rounds:        rounds,
		Files:         settings.files,
		Resume:        settings.resume,
		ResumeBrief:   settings.resumeBrief,
		Holder:        "a",
		ResultContext: settings.resultContext,
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.r.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.lease = p.r.attempts[onlyReport(t, p.r).GetAttemptId()].lease
	if settings.afterGrant != nil {
		settings.afterGrant(p.r, p.lease.GetAttemptId())
	}
	waitForAttempts(t, p.r)
	return deliveryFixture{p, sys, branch, h}
}

func (f deliveryFixture) round(t *testing.T) {
	t.Helper()
	uploadOnce(t, f.p.r)
	waitForAttempts(t, f.p.r)
	select {
	case err := <-f.p.r.failures:
		t.Fatal(err)
	default:
	}
}

func assertNoPush(t *testing.T, r *Runner) {
	t.Helper()
	var count int
	if err := r.db.QueryRow("SELECT count(*) FROM pushes").Scan(&count); err != nil || count != 0 {
		t.Fatalf("push intents = %d (error %v), want none", count, err)
	}
}

func debuggerFixScript(t *testing.T, report string) []byte {
	t.Helper()
	body := rolestest.Debugger(map[string]any{
		"commit":    map[string]string{"subject": deliveryCommit, "body": deliveryBody},
		"cause":     "Missing value",
		"ruled_out": "The input was readable",
	})
	return append(fileEvent(t, 0, "check-data", report), resultScript(t, body)...)
}

// A debugger fix must use the debugger's template and the ordinary path that
// checks the candidate and pushes it before reporting the result.
func TestDebuggerChecksAndPushesFix(t *testing.T) {
	const brief = "## Plan\n\nReuse the existing parser.\n"
	script := append(fileEvent(t, 0, "passed", "yes\n"), debuggerFixScript(t, passingCheck)...)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 2, checkEditedFile, "",
		deliveryTestOptions{role: "debugger", brief: brief})
	if len(f.harness.instructions) != 1 || !strings.Contains(f.harness.instructions[0], "Debug the failure in the brief.") ||
		!strings.Contains(f.harness.briefs[0], brief) {
		t.Fatalf("debugger launched with briefs %q and instructions %q", f.harness.briefs, f.harness.instructions)
	}
	f.round(t)
	f.finishPush(t)
	ref := f.p.ref()
	if got := fixtureGit(t, f.p.remote, "show", ref+":passed"); got != "yes\n" {
		t.Fatalf("debugger fix in pushed commit = %q", got)
	}
	if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "done" {
		t.Fatalf("debugger result after checked push = %v", result)
	}
}

// Reject ignoring role path classes, checking only the model's named report,
// or checking the paths before the mechanical fixes have run.
func TestInvestigatorDeliveryChecksRolePaths(t *testing.T) {
	const report = "docs/spikes/1-question.md"
	const body = `{"status":"done","answer":"answered","report":"docs/spikes/1-question.md","summary":"Answer the question.","commit":{"subject":"Report the answer","body":"Record the evidence."},"followups":[],"need":null}`
	const config = `
[commands]
check = ["/bin/sh", "-c", %q]
fix = [["/bin/sh", "-c", %q]]
timeout = "10s"
[environment]
shell = "default"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[paths]
documentation = ["docs/**/*.md"]
`
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name, extra, fix string
		passes           bool
	}{
		{name: "report only", passes: true},
		{name: "source change", extra: "docs/spikes/source.go"},
		{name: "source deletion by fix", fix: "rm source.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := fileEvent(t, 0, report, "The answer.\n")
			if tc.extra != "" {
				script = append(script, fileEvent(t, 0, tc.extra, "package source\n")...)
			}
			script = append(script, resultScript(t, body)...)
			check := "printf '%s\\n' '" + strings.TrimSpace(passingCheck) + "'"
			fix := tc.fix
			if fix == "" {
				fix = ":"
			}
			f := startDelivery(t, fake.New(bin, script), 1, "", "",
				deliveryTestOptions{
					role:         "investigator",
					baseFiles:    map[string]string{"source.go": "package source\n"},
					targetConfig: fmt.Sprintf(config, check, fix),
				})
			f.round(t)
			if tc.passes {
				f.finishPush(t)
				if got := fixtureGit(t, f.p.remote, "show", f.p.ref()+":"+report); got != "The answer.\n" {
					t.Fatalf("pushed report = %q", got)
				}
				if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "done" {
					t.Fatalf("report result = %v, want done", result)
				}
				return
			}
			if result := onlyReport(t, f.p.r).GetResult(); result.GetNeed() != measures.NeedRoundLimit || result.GetOutcome() != "stopped" {
				t.Fatalf("result = %v, want stopped at round limit", result)
			}
			assertNoPush(t, f.p.r)
			if count := f.p.r.units.(*processUnits).startCount(checkPrefix + f.p.lease.GetAttemptId()); count != 1 {
				t.Fatalf("started %d check units, want only fix", count)
			}
		})
	}
}

// Treating a hand-back as a fix would start a check and commit. Recording it
// under round 1 after a failed check would silently lose it.
func TestDebuggerHandBackRecordsCurrentRoundWithoutCommit(t *testing.T) {
	const (
		name = "hand-back.md"
		note = "The input is readable. Reproduce the missing value next."
	)
	body := rolestest.Debugger(map[string]any{
		"status":    "handed_back",
		"commit":    nil,
		"cause":     nil,
		"ruled_out": nil,
	})
	bin := buildHarnessExecutable(t)
	for _, afterCheck := range []bool{false, true} {
		label := "first turn"
		if afterCheck {
			label = "after failed check"
		}
		t.Run(label, func(t *testing.T) {
			handBack := fileResultScript(t, body, name, new(note))
			h := fake.New(bin, handBack)
			if afterCheck {
				fix := debuggerFixScript(t, failureReport(0, "unit-a"))
				fix = bytes.Replace(fix, []byte(`"End":"done"`), []byte(`"End":"done","Resume":"second"`), 1)
				h = fake.New(bin, fix).WithResume("second", handBack)
			}
			var client *holdRoundFiles
			f := startDelivery(t, h, 3, checkEditedFile, "", deliveryTestOptions{
				role: "debugger",
				configure: func(cfg *Config) {
					client = &holdRoundFiles{APIClient: cfg.Client}
					cfg.Client = client
				},
			})
			id := f.p.lease.GetAttemptId()
			wantChecks := 1 // context
			if afterCheck {
				f.round(t)
				f.round(t)
				files, err := f.sys.store.AttemptRoundFiles(t.Context(), id)
				if err != nil || len(files) != 2 || len(files[1]) != 1 || len(files[1]["report.md"]) == 0 ||
					len(files[2]) != 1 || string(files[2][name]) != note {
					t.Fatalf("round files = %v, error %v, want first check report and second round hand-back", files, err)
				}
				syncOnce(t, f.p.r)
				wantChecks += 2 // fix and check
			} else {
				assertFileBeforeResult(t, f.sys, f.p.r, client, id, name, note)
			}
			if result := f.sys.check(t, id, measures.StateEnded); result.Outcome != measures.OutcomeDone ||
				string(result.Result) != body || result.Need != "" {
				t.Fatalf("hand-back result = %+v, want done", result)
			}
			if checks := f.p.r.units.(*processUnits).startCount(checkPrefix + id); checks != wantChecks {
				t.Errorf("started %d check units, want %d", checks, wantChecks)
			}
			if head := strings.TrimSpace(fixtureGit(t, f.p.worktree, "rev-parse", "HEAD")); head != f.p.start {
				t.Errorf("hand-back changed worktree head to %s", head)
			}
			assertNoPush(t, f.p.r)
		})
	}
}

// An off-by-one runs a third check, or stops after the first matching report.
// Comparing only the names misses changes to omitted failures.
func TestDeliveryStopsAfterTwoFailures(t *testing.T) {
	bin := buildHarnessExecutable(t)
	var names []string
	for i := range 50 {
		names = append(names, fmt.Sprintf("test%02d", i))
	}
	for _, tc := range []struct {
		name, first, second, want string
		limit                     int
	}{
		{"same", failureReport(0, "unit-a"), failureReport(0, "unit-a"), "no_progress", 3},
		{"different", failureReport(0, "unit-a"), failureReport(0, "unit-b"), "round_limit", 2},
		{"omitted", failureReport(2, names...), failureReport(3, names...), "round_limit", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := workerScript(deliveryBody, tc.first, false, "second", 7)
			second := workerScript(deliveryBody, tc.second, false, "", 11)
			f := startDelivery(t, fake.New(bin, first).WithResume("second", second), tc.limit, checkEditedFile, "")
			units := f.p.r.units.(*processUnits)
			id := f.p.lease.GetAttemptId()
			if count := units.startCount(unitPrefix + id); count != 1 {
				t.Fatalf("started %d turns before acknowledging events, want one", count)
			}
			f.round(t)
			f.round(t)
			result := onlyReport(t, f.p.r).GetResult()
			if result.GetNeed() != tc.want || result.GetOutcome() != "stopped" {
				t.Fatalf("result = %v, want stopped for %s", result, tc.want)
			}
			if count := units.startCount(unitPrefix + id); count != 2 {
				t.Fatalf("started %d turns, want two", count)
			}
			rounds, err := f.sys.store.AttemptRoundFiles(t.Context(), id)
			if err != nil || len(rounds) != 2 || len(rounds[1]["report.md"]) == 0 || len(rounds[2]["report.md"]) == 0 {
				t.Fatalf("stored rounds = %v, %v, want reports for rounds 1 and 2", rounds, err)
			}
			// The Check unit name is shared with the context operation.
			if count := units.startCount(checkPrefix + id); count != 5 {
				t.Fatalf("started %d Check units, want context and two fix/check pairs", count)
			}
			assertNoPush(t, f.p.r)
		})
	}
}

// Starting a fresh session plays the failing script again, so no commit can
// pass. The passing commit must contain the second turn's work and both turns
// must contribute to usage.
func TestDeliveryResumesAndPushesOneCommit(t *testing.T) {
	first := workerScript(deliveryBody, failureReport(0, "unit-a"), false, "fix", 7)
	second := workerScript(deliveryBody, passingCheck, true, "", 11)
	const check = checkEditedFile + `
test ! -e ignored/worker-only || exit 2
test -f passed || exit 1
printf 'mutated by the check\n' > passed`
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), first).WithResume("fix", second), 3, check, "",
		deliveryTestOptions{advanceHead: true, fix: ": > ignored/worker-only"})
	if got := f.p.r.units.(*processUnits).spec(unitPrefix + f.p.lease.GetAttemptId()).Runtime; got != 4*time.Hour+30*time.Minute {
		t.Errorf("implementer unit runtime = %s, want 4h30m", got)
	}
	f.round(t)
	// The second turn ended, but its events never made it through upload.
	// Replay must use both the persisted base and the original resume reference.
	restarted := testRunner(t, f.p.r.cfg)
	restarted.pushProtocols = f.p.r.pushProtocols
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, restarted)
	if !slices.Equal(f.harness.decoded, []agent.Session{"fix", "fix"}) {
		t.Fatalf("decode resume references = %v, want fix at launch and replay", f.harness.decoded)
	}
	f.p.r = restarted
	f.round(t)
	if want := "prepare\ncontext\nrefresh\nfix\nrefresh\nfix\n"; readDeliveryFile(t, f.p.worktree, "ignored/order") != want {
		t.Fatalf("operation order = %q, want %q", readDeliveryFile(t, f.p.worktree, "ignored/order"), want)
	}
	if len(f.harness.briefs) != 2 ||
		!strings.Contains(f.harness.briefs[0], "flake.nix (dependency)") ||
		strings.Contains(f.harness.briefs[0], "absent") || strings.Contains(f.harness.briefs[0], "ignored/order") ||
		!strings.Contains(f.harness.briefs[1], "unit-a") ||
		!strings.Contains(f.harness.briefs[1], "/out/check-1.log") || strings.Contains(f.harness.briefs[1], "check stderr") {
		t.Errorf("worker briefs = %q", f.harness.briefs)
	}
	assertFocusedArguments(t, f.harness.briefs[0])
	if got := readDeliveryFile(t, f.p.r.layout.outDir("1", f.p.lease.GetAttemptId()), "check-1.log"); got != "check stderr\n" {
		t.Errorf("full log = %q", got)
	}

	f.finishPush(t)
	id := f.p.lease.GetAttemptId()
	ref := f.p.ref()
	commit := f.p.remoteRefs(t)[ref]
	if parent := strings.TrimSpace(fixtureGit(t, f.p.remote, "rev-parse", ref+"^")); parent != f.p.start {
		t.Errorf("parent = %s, want start head %s", parent, f.p.start)
	}
	if message := strings.TrimSpace(fixtureGit(t, f.p.remote, "show", "-s", "--format=%B", ref)); message != deliveryCommit+"\n\n"+deliveryBody+"\n\nAttempt-Id: "+id {
		t.Errorf("commit message = %q", message)
	}
	if got := strings.TrimSpace(fixtureGit(t, f.p.remote, "show", "-s", "--format=%an <%ae>%n%cn <%ce>", ref)); got != "seter-runner <seter-runner@localhost>\nseter-runner <seter-runner@localhost>" {
		t.Errorf("commit identities = %q", got)
	}
	if got := fixtureGit(t, f.p.remote, "show", commit+":passed"); got != "yes\n" {
		t.Errorf("second turn's committed edit = %q", got)
	}
	if got := fixtureGit(t, f.p.remote, "show", commit+":intervening"); got != "other runner\n" {
		t.Errorf("intervening change = %q", got)
	}
	if got := fixtureGit(t, f.p.worktree, "ls-files", "--", "passed"); got != "passed\n" {
		t.Errorf("passing file missing from the worktree index: %q", got)
	}
	if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "done" || !result.GetUsageFinal() || result.GetUsage()["model-a"].GetInput() != 18 {
		t.Fatalf("delivery result = %v, want done with both turns' final usage", result)
	}
	events, err := f.sys.store.AttemptEvents(t.Context(), id)
	if err != nil || len(events) != 8 || events[4].Sequence != 5 || events[4].Kind != agent.EventUsage {
		t.Errorf("event stream = %+v, %v, want both turns in one stream", events, err)
	}
}

func environmentStopScript(commands []string, session string, edits map[string]string) []byte {
	need := map[string]any{
		"kind":      "environment",
		"missing":   "The shell needs development tools",
		"commands":  commands,
		"blocks":    nil,
		"why":       nil,
		"issue":     nil,
		"tried":     nil,
		"state":     nil,
		"concluded": nil,
		"suggest":   nil,
		"category":  nil,
		"scope":     nil,
		"steps":     nil,
	}
	return deliveryStopScript(need, session, edits)
}

func deliveryStopScript(need map[string]any, session string, edits map[string]string) []byte {
	var script bytes.Buffer
	enc := json.NewEncoder(&script)
	for path, contents := range edits {
		_ = enc.Encode(map[string]any{"Kind": "file", "File": map[string]any{"Dir": 0, "Path": path, "Contents": contents}})
	}
	_ = enc.Encode(map[string]any{"Kind": "usage", "UsageDelta": map[string]int{"Input": 7}})
	_ = enc.Encode(map[string]any{
		"Kind": "result",
		"Result": map[string]any{
			"status":     "stopped",
			"need":       need,
			"summary":    nil,
			"commit":     nil,
			"risks":      nil,
			"decisions":  nil,
			"follow_ups": nil,
			"met":        nil,
			"workflow":   nil,
			"journey":    nil,
		},
	})
	end := map[string]any{"Kind": "end", "End": "done"}
	if session != "" {
		end["Resume"] = session
	}
	_ = enc.Encode(end)
	return script.Bytes()
}

// A second round, a fresh session, or an intermediate check would change
// either the observed operations or the result of this one-round delivery.
func TestDeliveryResumesAfterShellReload(t *testing.T) {
	before, after := newFakeNix(t), newFakeNix(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	targetGit, err := filepath.EvalSymlinks(git)
	if err != nil {
		t.Fatal(err)
	}
	after.id = sandbox.StoreRoot(targetGit)
	for _, root := range []string{sandbox.StoreRoot(git), after.id} {
		if root == "" {
			t.Fatal("git is outside the Nix store")
		}
		if !slices.Contains(after.closure, root) {
			after.closure = append(after.closure, root)
		}
	}
	after.vars["PATH"] += ":" + filepath.Dir(git)
	after.vars["SHELL_VAR"] = "from the reloaded shell"
	const editedFlake = "# The author added git to the shell.\n" + fixtureFlake
	first := environmentStopScript([]string{"git", "bash"}, "with-tools", map[string]string{"flake.nix": editedFlake})
	first = append([]byte(`{"Kind":"file","File":{"Dir":1,"Path":"lease.txt","Contents":"edited by first turn"}}`+"\n"), first...)
	second := workerScript(deliveryBody, passingCheck, true, "", 11)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), first).WithResume("with-tools", second), 1, checkEditedFile, "",
		deliveryTestOptions{
			files: map[string][]byte{"lease.txt": []byte("lease input")},
			configureRunner: func(r *Runner) {
				r.nix = func(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
					switch args[0] {
					case "print-dev-env":
						source, err := url.Parse(args[len(args)-1])
						if err != nil {
							return nil, err
						}
						flake, err := os.ReadFile(filepath.Join(source.Path, "flake.nix"))
						if err != nil {
							return nil, err
						}
						if string(flake) == editedFlake {
							return after.run(ctx, args, log)
						}
					case "path-info":
						if slices.Contains(args[2:], after.id) {
							return after.run(ctx, args, log)
						}
					}
					return before.run(ctx, args, log)
				}
			},
		})
	id := f.p.lease.GetAttemptId()
	assertNoPush(t, f.p.r)
	if result := onlyReport(t, f.p.r).GetResult(); result != nil {
		t.Fatalf("reported a terminal result before the next turn: %v", result)
	}
	if head := strings.TrimSpace(fixtureGit(t, f.p.worktree, "rev-parse", "HEAD")); head != f.p.start {
		t.Fatalf("worktree HEAD changed during reload: %s", head)
	}
	if got := readDeliveryFile(t, f.p.worktree, "ignored/order"); got != "prepare\ncontext\nrefresh\n" {
		t.Fatalf("operations before resume = %q", got)
	}
	if n := f.p.r.units.(*processUnits).startCount(unitPrefix + id); n != 1 {
		t.Fatalf("started %d turns before acknowledging the first turn's events", n)
	}
	f.round(t)
	if !slices.Equal(f.harness.resumes, []agent.Session{"with-tools"}) ||
		!slices.Equal(f.harness.decoded, []agent.Session{"with-tools"}) || len(f.harness.briefs) != 2 ||
		!strings.Contains(f.harness.briefs[1], "git: provided") || !strings.Contains(f.harness.briefs[1], "bash: provided") {
		t.Fatalf("resume = %v, decode = %v, briefs = %q", f.harness.resumes, f.harness.decoded, f.harness.briefs)
	}
	_, env := unwrapSandbox(f.p.r.units.(*processUnits).spec(unitPrefix + id).Argv)
	if !slices.Contains(env, "SHELL_VAR=from the reloaded shell") {
		t.Fatalf("resumed turn environment = %v", env)
	}
	if got := readDeliveryFile(t, f.p.r.layout.outDir("1", id), "lease.txt"); got != "edited by first turn" {
		t.Fatalf("resumed turn overwrote a lease file: %q", got)
	}
	if got := readDeliveryFile(t, f.p.worktree, "ignored/order"); got != "prepare\ncontext\nrefresh\nrefresh\nfix\n" {
		t.Fatalf("operations after resume = %q", got)
	}
	f.finishPush(t)
	if got := fixtureGit(t, f.p.remote, "show", f.p.ref()+":flake.nix"); got != editedFlake {
		t.Fatalf("committed declaration = %q", got)
	}
	if got := f.p.r.attempts[id].delivery.round; got != 1 {
		t.Fatalf("delivery used round %d", got)
	}
	if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "done" ||
		!result.GetUsageFinal() || result.GetUsage()["model-a"].GetInput() != 18 {
		t.Fatalf("result = %v, want done with both turns' usage counted once", result)
	}
}

type reloadFallbackHarness struct {
	*fake.Harness
	reloaded  *fake.Harness
	canResume bool
}

func (h reloadFallbackHarness) Capabilities() agent.Capabilities {
	caps := h.Harness.Capabilities()
	caps.Resume = h.canResume
	return caps
}

func (h reloadFallbackHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	if strings.Contains(spec.Brief, "## Shell reload") {
		return h.reloaded.Prepare(spec)
	}
	return h.Harness.Prepare(spec)
}

type failLaunchHarness struct {
	agent.Harness
	failAt   int
	prepares int
	err      error
}

func (h *failLaunchHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.prepares++
	if h.prepares == h.failAt {
		return agent.Launch{}, h.err
	}
	return h.Harness.Prepare(spec)
}

// Dropping the launch cause or settling with a blank result loses the
// execution classification or the usage of the turn that requested another.
func TestClassifiesLaunchPreparationFailures(t *testing.T) {
	bin := buildHarnessExecutable(t)
	invalidReview := strings.Replace(reviewerBody("null"), "flake.lock", "missing.go", 1)
	invalidDelivery := bytes.Replace(workerScript(deliveryBody, passingCheck, true, "repair", 7),
		[]byte(`"risks":[]`), []byte(`"risks":["Input contains <!--."]`), 1)
	for _, turn := range []struct {
		name      string
		script    []byte
		readOnly  bool
		buildStep bool
		starts    int
		input     int64
	}{
		{name: "initial read-only", readOnly: true},
		{name: "initial delivery"},
		{name: "read-only repair", script: withFileRepairSession(resultScript(t, invalidReview)), readOnly: true, starts: 1, input: 13},
		{name: "delivery repair", script: invalidDelivery, starts: 1, input: 7},
		{name: "delivery fix", script: workerScript(deliveryBody, failureReport(0, "unit-a"), false, "fix", 7), buildStep: true, starts: 1, input: 7},
		{name: "delivery reload", script: environmentStopScript([]string{"bash"}, "reload", nil), buildStep: true, starts: 1, input: 7},
	} {
		for _, failure := range []struct {
			name, diagnostic string
			err              error
		}{
			{name: "adapter error", diagnostic: "fixture adapter could not prepare", err: errors.New("fixture adapter could not prepare")},
			{name: "empty command", diagnostic: "the adapter returned no command"},
		} {
			t.Run(turn.name+"/"+failure.name, func(t *testing.T) {
				fakeHarness := fake.New(bin, turn.script)
				h := &failLaunchHarness{Harness: fakeHarness, failAt: turn.starts + 1, err: failure.err}
				var r *Runner
				var sys *leaseTestSystem
				if turn.readOnly {
					sys = startLeaseSystem(t)
					harness := &readFileHarness{Harness: fakeHarness}
					h.Harness = harness
					r = testRunner(t, runnerConfig(t, sys.client, "a-token", h))
					harness.runner = r
					sys.wantRole(t, washupWork, "reviewer")
					if err := r.sync(t.Context()); err != nil {
						t.Fatal(err)
					}
					waitForAttempts(t, r)
				} else {
					f := startDelivery(t, h, 2, checkEditedFile, "")
					r, sys = f.p.r, f.sys
					if turn.buildStep {
						f.round(t)
					}
				}
				id := onlyReport(t, r).GetAttemptId()
				uploadOnce(t, r)
				report := onlyReport(t, r)
				syncOnce(t, r)
				result := sys.check(t, id, measures.StateEnded)
				evidence, err := sys.store.AttemptEvidence(t.Context(), id)
				if err != nil || evidence.Cause != apitransport.CauseExecution || result.Outcome != measures.OutcomeFailed {
					t.Fatalf("launch result = %+v, evidence = %+v, error = %v", result, evidence, err)
				}
				if starts := r.units.(*processUnits).startCount(unitPrefix + id); starts != turn.starts || h.prepares != h.failAt {
					t.Fatalf("launches prepared = %d, started = %d, want %d and %d", h.prepares, starts, h.failAt, turn.starts)
				}
				if turn.starts == 0 {
					log, err := sys.store.AttemptLog(t.Context(), id)
					if err != nil || !strings.Contains(string(log), "prepare failed: "+failure.diagnostic) {
						t.Fatalf("attempt log = %q, error = %v, want prepare failure with %q", log, err, failure.diagnostic)
					}
				} else if input := report.GetResult().GetUsage()["model-a"].GetInput(); input != turn.input {
					t.Fatalf("first turn input = %d, want %d", input, turn.input)
				}
			})
		}
	}
}

// A failed evaluation must give the fresh turn a bounded diagnostic and the
// last usable shell. Its repair still gets the original delivery round.
func TestDeliveryReloadFailedEvaluationStartsFresh(t *testing.T) {
	bin := buildHarnessExecutable(t)
	first := environmentStopScript([]string{"bash"}, "unused-reference", map[string]string{brokenFile: "broken\n"})
	second := append([]byte(`{"Kind":"file","File":{"Dir":0,"Path":"BROKEN","Delete":true}}`+"\n"),
		workerScript(deliveryBody, passingCheck, true, "", 11)...)
	f := startDelivery(t, reloadFallbackHarness{Harness: fake.New(bin, first), reloaded: fake.New(bin, second)}, 1, checkEditedFile, "")
	if got := readDeliveryFile(t, f.p.worktree, "ignored/order"); got != "prepare\ncontext\n" {
		t.Fatalf("operations after failed evaluation = %q", got)
	}
	f.round(t)
	if len(f.harness.resumes) != 0 || len(f.harness.briefs) != 2 {
		t.Fatalf("fresh launch resumes = %v, briefs = %q", f.harness.resumes, f.harness.briefs)
	}
	brief := f.harness.briefs[1]
	for _, want := range []string{deliveryBrief, "bash: missing", "kept the previous shell", "nix log line 100"} {
		if !strings.Contains(brief, want) {
			t.Errorf("fresh brief lacks %q: %s", want, brief)
		}
	}
	if strings.Contains(brief, "nix log line 1\n") {
		t.Error("fresh brief contains the start of the unbounded diagnostic")
	}
	id := f.p.lease.GetAttemptId()
	_, env := unwrapSandbox(f.p.r.units.(*processUnits).spec(unitPrefix + id).Argv)
	if !slices.Contains(env, "SHELL_VAR=from the shell") {
		t.Fatalf("repair turn environment = %v", env)
	}
	f.finishPush(t)
}

// Treating host PATH as part of the shell or spending a check round during
// reload would prevent the second missing lookup from producing a prerequisite.
func TestDeliveryReloadExhaustionReportsPrerequisite(t *testing.T) {
	const command = "runner-host-only"
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, command), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", host+":"+os.Getenv("PATH"))
	nix := newFakeNix(t)
	// Even a non-store entry in the realised PATH cannot supply the command.
	nix.vars["PATH"] += ":" + host
	first := environmentStopScript([]string{command, "bash"}, "still-missing", nil)
	harness := fake.New(buildHarnessExecutable(t), first).WithResume("still-missing", first)
	f := startDelivery(t, harness, 1, "exit 2", "", deliveryTestOptions{
		configureRunner: func(r *Runner) { r.nix = nix.run },
	})
	if result := onlyReport(t, f.p.r).GetResult(); result != nil {
		t.Fatalf("first miss terminated delivery: %v", result)
	}
	f.round(t)
	restarted := testRunner(t, f.p.r.cfg)
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, restarted)
	if !slices.Equal(f.harness.decoded, []agent.Session{"still-missing", "still-missing"}) {
		t.Fatalf("resumed and replayed sessions = %v", f.harness.decoded)
	}
	uploadOnce(t, restarted)
	assertNoPush(t, f.p.r)
	id := f.p.lease.GetAttemptId()
	result := onlyReport(t, restarted).GetResult()
	if result.GetOutcome() != "stopped" || result.GetNeed() != "prerequisite" ||
		result.GetUsage()["model-a"].GetInput() != 14 {
		t.Fatalf("exhausted result = %v", result)
	}
	tmpl, err := roles.Load("implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := tmpl.ValidateStored(result.GetBody()); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Need struct {
			Blocks string
			Issue  *int
		}
	}
	if err := json.Unmarshal(result.GetBody(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Need.Issue != nil || !strings.Contains(body.Need.Blocks, "Shell reload 2 of 2") ||
		!strings.Contains(body.Need.Blocks, command+": missing") || !strings.Contains(body.Need.Blocks, "bash: provided") {
		t.Fatalf("prerequisite does not carry the last lookup: %s", result.GetBody())
	}
	if got := readDeliveryFile(t, f.p.worktree, "ignored/order"); got != "prepare\ncontext\nrefresh\nrefresh\n" {
		t.Fatalf("operations = %q", got)
	}
	if n := f.p.r.units.(*processUnits).startCount(unitPrefix + id); n != 2 {
		t.Fatalf("started %d turns, want two", n)
	}
}

// After two successful reloads, a new request must produce a typed
// prerequisite with the last report instead of failing or evaluating again.
func TestDeliveryReloadStopsRepeatedRequestsForAvailableTool(t *testing.T) {
	nix := newFakeNix(t)
	first := environmentStopScript([]string{"bash"}, "first", map[string]string{"flake.nix": fixtureFlake + "\n# First reload\n"})
	second := environmentStopScript([]string{"bash"}, "second", map[string]string{"flake.nix": fixtureFlake + "\n# Second reload\n"})
	third := environmentStopScript([]string{"tool3"}, "", map[string]string{"flake.nix": fixtureFlake + "\n# Third request\n"})
	harness := fake.New(buildHarnessExecutable(t), first).WithResume("first", second).WithResume("second", third)
	f := startDelivery(t, harness, 1, "exit 2", "", deliveryTestOptions{
		configureRunner: func(r *Runner) { r.nix = nix.run },
	})
	for range 2 {
		if result := onlyReport(t, f.p.r).GetResult(); result != nil {
			t.Fatalf("reported a terminal result before the allowance was spent: %v", result)
		}
		f.round(t)
	}
	f.round(t) // Acknowledge the last turn's events before reading its terminal result.
	assertNoPush(t, f.p.r)
	if got := nix.count("print-dev-env"); got != 3 {
		t.Fatalf("Nix evaluated %d times, want one prepare and two reloads", got)
	}
	report := onlyReport(t, f.p.r)
	result := report.GetResult()
	if result.GetOutcome() != "stopped" || result.GetNeed() != "prerequisite" {
		t.Fatalf("result after more requests than the allowance = %v", result)
	}
	attempt := f.p.r.attempts[report.GetAttemptId()]
	resultContext, err := f.p.r.attemptResultContext(attempt)
	if err != nil {
		t.Fatal(err)
	}
	if err := attempt.prepared.role.Validate(result.GetBody(), resultContext); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Need struct {
			Blocks string
			Issue  *int
		}
	}
	if err := json.Unmarshal(result.GetBody(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Need.Issue != nil || !strings.HasPrefix(body.Need.Blocks, "## Shell reload allowance spent\n") ||
		!strings.Contains(body.Need.Blocks, "- tool3: not verified (reload allowance spent)") ||
		!strings.Contains(body.Need.Blocks, "## Shell reload 2 of 2\n\n- bash: provided") {
		t.Fatalf("prerequisite does not carry the unverified request and last report: %s", result.GetBody())
	}
	if got := readDeliveryFile(t, f.p.worktree, "ignored/order"); got != "prepare\ncontext\nrefresh\nrefresh\n" {
		t.Fatalf("operations = %q", got)
	}
}

// A fix turn that stops without a session must hand its check history to
// the fresh turn after reload, along with the shell report.
func TestDeliveryReloadFreshFixTurnReceivesMechanicalHandover(t *testing.T) {
	bin := buildHarnessExecutable(t)
	first := workerScript(deliveryBody, failureReport(0, "round-one-test"), false, "fix", 7)
	fix := environmentStopScript([]string{"bash"}, "", nil)
	after := workerScript(deliveryBody, passingCheck, true, "", 11)
	harness := reloadFallbackHarness{
		Harness:   fake.New(bin, first).WithResume("fix", fix),
		reloaded:  fake.New(bin, after),
		canResume: true,
	}
	nix := newFakeNix(t)
	f := startDelivery(t, harness, 2, checkEditedFile, "", deliveryTestOptions{
		configureRunner: func(r *Runner) { r.nix = nix.run },
	})
	f.round(t)
	if len(f.harness.briefs) != 3 || !slices.Equal(f.harness.resumes, []agent.Session{"fix"}) {
		t.Fatalf("briefs = %q, resumes = %v, want a fresh turn after the fix turn", f.harness.briefs, f.harness.resumes)
	}
	brief := f.harness.briefs[2]
	for _, want := range []string{deliveryBrief, "## Mechanical handover\n\n### Round 1", "round-one-test", "## Shell reload 1 of 2\n\n- bash: provided"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("fresh brief lacks %q: %s", want, brief)
		}
	}
	f.round(t)
	f.finishPush(t)
}

// Adoption of an interrupted delivery accounts for its last turn. A replayed
// environment request must not look like a typed terminal need to WorkItem.
func TestDeliveryAdoptsInterruptedShellReload(t *testing.T) {
	first := environmentStopScript([]string{"bash"}, "", nil)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), first), 1, "exit 2", "")
	restarted := testRunner(t, f.p.r.cfg)
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, restarted)
	select {
	case err := <-restarted.failures:
		t.Fatal(err)
	default:
	}
	uploadOnce(t, restarted)
	result := onlyReport(t, restarted).GetResult()
	if result.GetOutcome() != "stopped" || result.GetNeed() != "" || len(result.GetBody()) != 0 ||
		result.GetUsage()["model-a"].GetInput() != 7 {
		t.Fatalf("adopted result = %v", result)
	}
	evidence, err := f.sys.store.AttemptEvidence(t.Context(), f.p.lease.GetAttemptId())
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Cause != "" {
		t.Fatalf("valid environment request has terminal cause %q", evidence.Cause)
	}
}

// Reject every malformed name before evaluation, and leave the regular
// handover path and its typed result intact.
func TestDeliveryReloadRejectsInvalidNamesAndPreservesHandover(t *testing.T) {
	bin := buildHarnessExecutable(t)
	handover := map[string]any{
		"kind":      "handover",
		"missing":   "The fixture needs another approach",
		"tried":     "Tried the shell change.",
		"state":     "The edits are in the worktree.",
		"concluded": "The scope needs splitting.",
		"suggest":   "split",
		"blocks":    nil,
		"why":       nil,
		"issue":     nil,
		"commands":  nil,
		"category":  nil,
		"scope":     nil,
		"steps":     nil,
	}
	for _, tc := range []struct {
		name, outcome, need string
		script              []byte
	}{
		{"relative path", "failed", "", environmentStopScript([]string{"bash", "bin/bash"}, "", nil)},
		{"absolute path", "failed", "", environmentStopScript([]string{"/bin/bash"}, "", nil)},
		{"parent path", "failed", "", environmentStopScript([]string{".."}, "", nil)},
		{"whitespace", "failed", "", environmentStopScript([]string{"bash -c"}, "", nil)},
		{"handover", "stopped", "handover", deliveryStopScript(handover, "", nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nix := newFakeNix(t)
			f := startDelivery(t, fake.New(bin, tc.script), 1, "exit 2", "", deliveryTestOptions{
				configureRunner: func(r *Runner) { r.nix = nix.run },
			})
			f.round(t)
			result := onlyReport(t, f.p.r).GetResult()
			if result.GetOutcome() != tc.outcome || result.GetNeed() != tc.need ||
				tc.need == "handover" && !strings.Contains(string(result.GetBody()), `"suggest":"split"`) {
				t.Fatalf("result = %v", result)
			}
			if nix.count("print-dev-env") != 1 || readDeliveryFile(t, f.p.worktree, "ignored/order") != "prepare\ncontext\n" {
				t.Fatal("unexpected shell evaluation or target command after the turn")
			}
			assertNoPush(t, f.p.r)
		})
	}
}

// Cancellation needs to stop evaluation, release the build slot, and report
// only the canceled attempt even when the turn left a valid environment need.
func TestDeliveryCancelsShellReload(t *testing.T) {
	nix := newFakeNix(t)
	entered, stopped := make(chan struct{}), make(chan error, 1)
	script := environmentStopScript([]string{"bash"}, "unused-reference", map[string]string{"shell-input": "changed"})
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 1, "exit 2", "", deliveryTestOptions{
		configureRunner: func(r *Runner) {
			r.nix = func(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
				if args[0] == "print-dev-env" {
					source, err := url.Parse(args[len(args)-1])
					if err != nil {
						return nil, err
					}
					if _, err := os.Stat(filepath.Join(source.Path, "shell-input")); err == nil {
						close(entered)
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				return nix.run(ctx, args, log)
			}
		},
		afterGrant: func(r *Runner, id string) {
			go func() {
				select {
				case <-entered:
				case <-t.Context().Done():
					stopped <- t.Context().Err()
					return
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				var slotErr error
				if r.held["build"] != 1 || r.held["agent"] != 0 || r.attempts[id].result != nil {
					slotErr = fmt.Errorf("slots during reload = %v, result = %v", r.held, r.attempts[id].result)
				}
				stopped <- errors.Join(slotErr, r.stop(t.Context(), id))
			}()
		},
	})
	if err := waitFor(t, stopped); err != nil {
		t.Fatal(err)
	}
	f.round(t)
	assertNoPush(t, f.p.r)
	if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "stopped" || result.GetNeed() != "" ||
		len(result.GetBody()) != 0 || result.GetUsage()["model-a"].GetInput() != 7 {
		t.Fatalf("canceled reload result = %v", result)
	}
	if f.p.r.held["build"] != 0 || len(f.harness.briefs) != 1 {
		t.Fatalf("slots after cancellation = %v, prepared turns = %d", f.p.r.held, len(f.harness.briefs))
	}
}

// Recording the pre-fix shell or keeping the post-fix identity only in
// memory would report the wrong identity after a restart.
func TestDeliveryReportsPostFixEnvironmentAfterRestart(t *testing.T) {
	const marker = "shell-input"
	before, after := newFakeNix(t), newFakeNix(t)
	if len(after.closure) < 2 {
		t.Fatal("fixture requires two environment store paths")
	}
	after.id = after.closure[1]
	after.vars["SHELL_VAR"] = "after fix"
	script := workerScript(deliveryBody, passingCheck, true, "", 7)
	check := "test \"$SHELL_VAR\" = 'after fix' || exit 2\n" + checkEditedFile
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 1, check, "", deliveryTestOptions{
		fix: ": > " + marker,
		configureRunner: func(r *Runner) {
			r.nix = func(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
				switch args[0] {
				case "print-dev-env":
					source, err := url.Parse(args[len(args)-1])
					if err != nil {
						return nil, err
					}
					if _, err := os.Stat(filepath.Join(source.Path, marker)); err == nil {
						return after.run(ctx, args, log)
					} else if !errors.Is(err, os.ErrNotExist) {
						return nil, err
					}
				case "path-info":
					if slices.Contains(args[2:], after.id) {
						return after.run(ctx, args, log)
					}
				}
				return before.run(ctx, args, log)
			}
		},
	})
	f.round(t)

	r := f.p.r
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := testRunner(t, r.cfg)
	restarted.pushProtocols = r.pushProtocols
	f.p.r = restarted
	f.finishPush(t)

	id := f.p.lease.GetAttemptId()
	commit := f.p.remoteRefs(t)[f.p.ref()]
	if head, _ := f.branch.state(); commit == "" || head != commit {
		t.Fatalf("branch = %q, pushed commit = %q, want the checked commit on both refs", head, commit)
	}
	assertEnvironment := func() {
		t.Helper()
		if identity, known, err := f.sys.store.CommitEnvironment(t.Context(), commit); err != nil || !known || identity != after.id {
			t.Fatalf("environment for %s = (%q, %t, %v), want %s", commit, identity, known, err, after.id)
		}
	}
	assertEnvironment()

	// Losing the acknowledgement causes the runner to resend the same report.
	if _, err := restarted.db.Exec("UPDATE pushes SET state = ? WHERE attempt_id = ? AND number = 1", pushPushed, id); err != nil {
		t.Fatal(err)
	}
	if reports := requestOnce(t, restarted).GetPushes(); len(reports) != 1 ||
		reports[0].GetCommit() != commit || reports[0].GetEnvironment() != after.id {
		t.Fatalf("replayed reports = %v, want one for %s with environment %s", reports, commit, after.id)
	}
	syncOnce(t, restarted)
	if reports := requestOnce(t, restarted).GetPushes(); len(reports) != 0 {
		t.Fatalf("reports after replay acknowledgement = %v, want none", reports)
	}
	if pushes, err := f.sys.store.Pushes(t.Context(), id); err != nil || len(pushes) != 1 || pushes[0].Commit != commit {
		t.Fatalf("recorded pushes after replay = (%+v, %v), want one for %s", pushes, err, commit)
	}
	assertEnvironment()
}

// Neutralising Markdown or joining the arguments into a flat shell string
// loses executable names, empty arguments, and escaped characters.
func assertFocusedArguments(t *testing.T, brief string) {
	t.Helper()
	var args []string
	for line := range strings.SplitSeq(brief, "\n") {
		if quoted, ok := strings.CutPrefix(line, "    "); ok {
			arg, err := strconv.Unquote(quoted)
			if err != nil {
				t.Fatal(err)
			}
			args = append(args, arg)
		}
	}
	want := []string{"./node_modules/@scope/tool/bin/check", "--label", "two words", "", "quote \"$'\nline"}
	if !slices.Equal(args, want) {
		t.Fatalf("focused arguments = %q, want %q", args, want)
	}
}

// A fresh turn needs both the original brief and the reports it missed.
func TestDeliveryFreshTurnsReceiveMechanicalHandover(t *testing.T) {
	const fix = `failure=first
if [ -f ignored/first ]; then failure=second; fi
if [ -f ignored/second ]; then failure=third; fi
: > "ignored/$failure"
printf '%s\n' "$failure" > phase`
	const check = `IFS= read -r failure < phase
printf '{"status":"fail","summary":"red","failures":[{"name":"%s","message":"failed"}]}\n' "$failure"
exit 1`
	script := workerScript(deliveryBody, "", false, "", 7)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 3, check, "", deliveryTestOptions{fix: fix})
	f.round(t)
	f.round(t)
	f.round(t)
	if len(f.harness.briefs) != 3 {
		t.Fatalf("briefs = %q, want three fresh turns", f.harness.briefs)
	}
	brief := f.harness.briefs[2]
	for _, want := range []string{deliveryBrief, "Mechanical handover", "Round 1", "first", "Round 2", "second"} {
		if !strings.Contains(brief, want) {
			t.Errorf("last brief misses %q: %s", want, brief)
		}
	}
	assertFocusedArguments(t, brief)
	if result := onlyReport(t, f.p.r).GetResult(); result.GetNeed() != "round_limit" {
		t.Fatalf("result = %v, want it to reach the round limit", result)
	}
}

// A fresh fix turn has no session to resume, but it must keep the existing input.
func TestDeliveryKeepsLeaseFilesAcrossFreshTurns(t *testing.T) {
	const name = "build.log"
	script := workerScript(deliveryBody, failureReport(0, "broken"), false, "", 7)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 2, checkEditedFile, "",
		deliveryTestOptions{files: map[string][]byte{name: []byte("original build log")}})
	r, lease := f.p.r, f.p.lease
	id := lease.GetAttemptId()
	path := filepath.Join(r.layout.outDir(lease.GetWorkItem(), id), name)
	if got, err := os.ReadFile(path); err != nil || string(got) != "original build log" {
		t.Fatalf("first turn's input = %q (%v)", got, err)
	}
	// Let the first check finish while the fix turn waits for its agent slot.
	r.held["agent"] = 1
	f.round(t)
	if a := r.attempts[id]; a.delivery.round != 2 || a.prepared.resume != nil {
		t.Fatal("expected a fresh second turn after the failed check")
	}
	const edited = "updated after the first round"
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	starts := 0
	r.units = &attemptStartObserver{
		units: r.units,
		beforeStart: func(id string) {
			starts++
			if got, err := os.ReadFile(path); err != nil || string(got) != edited {
				t.Errorf("second turn's input = %q (%v), want %q", got, err, edited)
			}
		},
	}
	r.held["agent"] = 0
	f.round(t)
	if starts != 1 {
		t.Fatalf("fix turn started %d times, want once", starts)
	}
}

// A status-only failure key would stop after two different refresh errors.
func TestDeliveryComparesMechanicalDiagnostics(t *testing.T) {
	const refresh = `if [ ! -e ignored/tried ]; then
  : > ignored/tried
  printf 'missing dependency\n' >&2
else
  printf 'unsupported dependency version\n' >&2
fi
exit 1`
	script := workerScript(deliveryBody, passingCheck, true, "", 7)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 4, checkEditedFile, "", deliveryTestOptions{refresh: refresh})
	f.round(t)
	f.round(t)
	f.round(t)
	id := f.p.lease.GetAttemptId()
	rounds, err := f.sys.store.AttemptRoundFiles(t.Context(), id)
	if err != nil || len(rounds) != 3 || !bytes.Contains(rounds[1]["report.md"], []byte("missing dependency")) ||
		!bytes.Contains(rounds[2]["report.md"], []byte("unsupported dependency version")) {
		t.Fatalf("rounds = %v, %v, want three rounds with distinct first and second diagnostics", rounds, err)
	}
	if result := onlyReport(t, f.p.r).GetResult(); result.GetNeed() != "no_progress" {
		t.Fatalf("result = %v, want no progress after the same diagnostic in rounds 2 and 3", result)
	}
}

// Checking Failed first would hide the timeout diagnosis when both flags are set.
func TestReadCheckReportClassifiesAbnormalExit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state unitState
		want  string
	}{
		{"timeout", unitState{TimedOut: true, Failed: true}, "timed out"},
		{"abnormal exit", unitState{Failed: true}, "did not exit normally"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{}
			_, err := r.readCheckReport(t.Context(), &apiv1.Lease{Kind: apitransport.KindRole}, tc.state, "", "", target.MaxCommandDocumentBytes)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("readCheckReport error = %v, want %q", err, tc.want)
			}
		})
	}
}

// A non-positive byte limit must fail before opening stdout.
func TestReadCheckReportRequiresPositiveLimit(t *testing.T) {
	r := &Runner{}
	for _, limit := range []int{0, -1} {
		_, err := r.readCheckReport(t.Context(), &apiv1.Lease{}, unitState{}, "", "", limit)
		if err == nil || !strings.Contains(err.Error(), "positive byte limit") {
			t.Fatalf("readCheckReport with limit %d: %v", limit, err)
		}
	}
}

// An oversized check report must be recorded as a could-not-run result.
func TestDeliveryRejectsOversizedCheckReport(t *testing.T) {
	script := workerScript(deliveryBody, passingCheck, true, "", 7)
	check := fmt.Sprintf("head -c %d /dev/zero", target.MaxCommandDocumentBytes+1)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 1, check, "")
	f.round(t)
	rounds, err := f.sys.store.AttemptRoundFiles(t.Context(), f.p.lease.GetAttemptId())
	if err != nil {
		t.Fatal(err)
	}
	if report := string(rounds[1]["report.md"]); !strings.Contains(report, "check could not run.") ||
		!strings.Contains(report, fmt.Sprintf("exceeds %d bytes", target.MaxCommandDocumentBytes)) {
		t.Fatalf("stored round report = %q, want a check size error", report)
	}
	assertNoPush(t, f.p.r)
}

// A generic setup error would omit the leftover file, and trimming Git's
// output would lose its leading space.
func TestDeliveryReportsUnexpectedCheckSource(t *testing.T) {
	script := workerScript(deliveryBody, passingCheck, true, "", 7)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 1, checkEditedFile, "", deliveryTestOptions{
		prepare: `: > ' leftover.txt'`,
		fix:     `rm -f ' leftover.txt'`,
	})
	f.round(t)
	rounds, err := f.sys.store.AttemptRoundFiles(t.Context(), f.p.lease.GetAttemptId())
	if err != nil {
		t.Fatal(err)
	}
	if report := string(rounds[1]["report.md"]); !strings.Contains(report, `" leftover.txt"`) {
		t.Fatalf("stored round report = %q, want the quoted leftover path", report)
	}
	assertNoPush(t, f.p.r)
}

// A successful SQLite insert of the intent must roll back if saving the
// finished attempt fails. Otherwise restarting could push a stopped attempt.
func TestDeliveryPersistsPassingResultAndPushTogether(t *testing.T) {
	r := testRunner(t, Config{Root: t.TempDir()})
	lease := testLease("atomic", strings.Repeat("a", 64))
	a := &attempt{lease: lease, phase: started}
	if err := r.saveAttempt(a); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`CREATE TRIGGER refuse_result BEFORE UPDATE ON attempts
		WHEN NEW.phase = 'ended' BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	result := &apiv1.AttemptResult{Outcome: "done", UsageSequence: 1}
	commit := strings.Repeat("b", 64)
	const environment = "checked-shell"
	if err := r.finishPassingPush(a, commit, environment, result); err == nil || a.phase != started {
		t.Fatalf("finishing a refused result changed the attempt: %s, %v", a.phase, err)
	}
	assertNoPush(t, r)
	var count int
	if err := r.db.QueryRow("SELECT count(*) FROM push_environments").Scan(&count); err != nil || count != 0 {
		t.Fatalf("environments after refusing result = %d, %v, want none", count, err)
	}
	if _, err := r.db.Exec("DROP TRIGGER refuse_result"); err != nil {
		t.Fatal(err)
	}
	if err := r.finishPassingPush(a, commit, environment, result); err != nil {
		t.Fatal(err)
	}
	restarted := testRunner(t, r.cfg)
	if held := restarted.attempts[lease.GetAttemptId()]; held.phase != ended || !proto.Equal(held.result, result) {
		t.Fatalf("restarted attempt = %s, %v, want the passing result", held.phase, held.result)
	}
	var recorded string
	if err := restarted.db.QueryRow("SELECT commit_hash FROM pushes WHERE attempt_id = ?", lease.GetAttemptId()).Scan(&recorded); err != nil || recorded != commit {
		t.Fatalf("durable push = %q, %v, want %s", recorded, err, commit)
	}
	if err := restarted.db.QueryRow("SELECT environment FROM push_environments WHERE attempt_id = ? AND number = 1",
		lease.GetAttemptId()).Scan(&recorded); err != nil || recorded != environment {
		t.Fatalf("durable push environment = %q, %v, want %s", recorded, err, environment)
	}
}

// A restart after recording the passing result can leave committed additions
// untracked locally. Aligning the index with that exact recorded commit must
// keep those files, even when Git would refuse an ordinary checkout.
func TestDeliveryRecoversIndexForRecordedPassingHead(t *testing.T) {
	p := newPushRepo(t, nil)
	r := p.r
	lease := testLease("atomic", p.start)
	a := &attempt{lease: lease, phase: started}
	path := filepath.Join(p.worktree, "addition")
	if err := os.WriteFile(path, []byte("checked content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err := r.worktreeGitArgs(t.Context(), p.worktree)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.worktreeTree(t.Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	message, err := field.NewCommitMessage(deliveryCommit, deliveryBody)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := r.commitDelivery(t.Context(), lease, tree, message)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.finishPassingPush(a, commit, "", &apiv1.AttemptResult{Outcome: "done"}); err != nil {
		t.Fatal(err)
	}
	next := testLease("next", commit)
	if err := r.checkoutDeliveryHead(t.Context(), next, args); err != nil {
		t.Fatal(err)
	}
	if got := fixtureGit(t, p.worktree, "ls-files", "--", "addition"); got != "addition\n" {
		t.Fatalf("index after restart = %q, want addition", got)
	}
	if got := readDeliveryFile(t, p.worktree, "addition"); got != "checked content\n" {
		t.Fatalf("worktree file after restart = %q", got)
	}
}

func TestDeliveryResetWritesRunnerReflogIdentity(t *testing.T) {
	for _, name := range []string{"unset", "machine"} {
		t.Run(name, func(t *testing.T) {
			for _, key := range []string{"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
				t.Setenv(key, "")
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			if name == "machine" {
				t.Setenv("GIT_COMMITTER_NAME", "Machine User")
				t.Setenv("GIT_COMMITTER_EMAIL", "machine@example.invalid")
			}
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

			p := newPushRepo(t, nil)
			ctx := t.Context()
			lease := testLease("reflog", p.start)
			writeTestFile(t, filepath.Join(p.worktree, "addition"), "checked content\n")
			args, err := p.r.worktreeGitArgs(ctx, p.worktree)
			if err != nil {
				t.Fatal(err)
			}
			tree, err := p.r.worktreeTree(ctx, args)
			if err != nil {
				t.Fatal(err)
			}
			message, err := field.NewCommitMessage(deliveryCommit, deliveryBody)
			if err != nil {
				t.Fatal(err)
			}
			commit, err := p.r.commitDelivery(ctx, lease, tree, message)
			if err != nil {
				t.Fatal(err)
			}
			if err := advanceDeliveryWorktree(ctx, lease, args, commit); err != nil {
				t.Fatal(err)
			}
			dir, err := p.r.linkedGitDir(ctx, p.worktree)
			if err != nil {
				t.Fatal(err)
			}
			log := readDeliveryFile(t, dir, filepath.Join("logs", "HEAD"))
			entries := strings.Split(strings.TrimSuffix(log, "\n"), "\n")
			if last := entries[len(entries)-1]; !strings.HasPrefix(last, p.start+" "+commit+" ") {
				t.Fatalf("last reflog entry = %q, want reset from %s to %s", last, p.start, commit)
			}
			const identity = "seter-runner <seter-runner@localhost>"
			for _, entry := range entries {
				fields := strings.SplitN(entry, " ", 3)
				if len(fields) != 3 || !strings.HasPrefix(fields[2], identity+" ") {
					t.Errorf("reflog entry = %q, want committer %s", entry, identity)
				}
			}
		})
	}
}

type delayedPrepareStop struct {
	units
	entered, allowStop chan struct{}
}

func (u delayedPrepareStop) stop(ctx context.Context, name string) error {
	if strings.HasPrefix(name, fetchPrefix) {
		close(u.entered)
		select {
		case <-u.allowStop:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return u.units.stop(ctx, name)
}

// A stop cannot publish a result or start context until the manager has
// confirmed that the preparation command lost its writable mount.
func TestDeliveryStopsPrepareBeforeEnding(t *testing.T) {
	r, _, repo := prepareFixture(t)
	u := delayedPrepareStop{r.units, make(chan struct{}), make(chan struct{})}
	r.units = u
	lease := testLease("preparing", repo.main)
	lease.Role, lease.RoundLimit = "implementer", 1
	lease.Prepare = &apiv1.Command{Args: []string{"/bin/sh", "-c", "exec sleep 60"}}
	lease.Context = &apiv1.Command{Args: []string{"/bin/sh", "-c", "exit 0"}}
	lease.Check = lease.Context
	id := lease.GetAttemptId()
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitUntil(t, "prepare command to start", func() bool {
		return u.units.(*processUnits).startCount(fetchPrefix+id) == 1
	})
	// Admission must reserve the upcoming model slot while preparation holds build.
	capacity := requestOnce(t, r)
	receiveOnce(t, r, &apiv1.SyncResponse{Stop: []string{id}, Acknowledged: []string{id}})
	waitFor(t, u.entered)
	a := onlyReport(t, r)
	close(u.allowStop)
	if a.GetResult() != nil || a.GetAttemptId() != id {
		t.Fatalf("report during command shutdown = %v", a)
	}
	waitForAttempts(t, r)
	if free := capacity.GetFreeSlots(); free["agent"] != 0 || free["build"] != 0 || capacity.GetBuildQueued() {
		t.Fatalf("capacity during prepare = %v, want agent and build reserved with no queued build", capacity)
	}
	if result := onlyReport(t, r).GetResult(); result != nil {
		t.Fatalf("result before terminal event acknowledgement = %v", result)
	}
	uploadOnce(t, r)
	if result := onlyReport(t, r).GetResult(); result.GetOutcome() != "stopped" {
		t.Fatalf("result = %v, want stopped after cleanup", result)
	}
	if names, err := u.list(t.Context(), ""); err != nil || len(names) != 0 ||
		u.units.(*processUnits).startCount(checkPrefix+id) != 0 {
		t.Fatalf("units after stop = %v, %v, want no live unit or context launch", names, err)
	}
}

// Reload must discard the previous environment's private build artifacts
// before a Fetch command can see them.
func TestDeliveryReseedsCacheAfterReload(t *testing.T) {
	r, original, repo := prepareFixture(t)
	lease := testLease("cache", repo.main)
	lease.Role, lease.RoundLimit = "implementer", 1
	lease.Check = &apiv1.Command{Args: []string{"/bin/sh", "-c", `printf '%s' "$1"`, "check", passingCheck}}
	cache := r.layout.cacheDir("1")
	stale := filepath.Join(cache, "old")
	lease.Refresh = &apiv1.Command{Args: []string{
		"/bin/sh",
		"-c",
		`test ! -e "$1" || { printf 'old cache entry\n' >&2; exit 1; }`,
		"refresh",
		stale,
	}}
	p := r.prepareAttempt(t.Context(), lease, prepareInput{})
	if p.err != nil {
		t.Fatal(p.err)
	}
	next := newFakeNix(t)
	for _, id := range next.closure {
		if id != original.id {
			next.id = id
			break
		}
	}
	if next.id == original.id {
		t.Fatal("fixture requires two environment store paths")
	}
	r.nix = next.run
	for path, data := range map[string]string{stale: "old artifact", filepath.Join(p.step.(*prepared).worktree, "shell-input"): "changed"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(r.layout.outDir("1", lease.GetAttemptId()), 0o700); err != nil {
		t.Fatal(err)
	}
	message, err := field.NewCommitMessage(deliveryCommit, deliveryBody)
	if err != nil {
		t.Fatal(err)
	}
	outcome := r.checkRound(t.Context(), &attempt{lease: lease, prepared: p.step.(*prepared)}, 1, message)
	if outcome.failed || outcome.commit == "" || outcome.env.ID != next.id {
		t.Fatalf("check with reloaded cache = %+v", outcome)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old cache entry survives reload: %v", err)
	}
}

func TestDeliveryDistinguishesMissingFlakesFromMissingCommit(t *testing.T) {
	r, _, repo := prepareFixture(t)
	lease := testLease("flakes", repo.main)
	lease.Flakes = "missing.txt"
	lease.CommandTimeoutMillis = 250
	failures := []target.Failure{{Name: "flake"}}
	if only, err := r.flakeInput(t.Context(), lease, failures); err != nil || len(only) != 0 {
		t.Fatalf("missing flake file = %v, %v, want an empty list", only, err)
	}
	lease.ConfigCommit = strings.Repeat("f", len(repo.main))
	if only, err := r.flakeInput(t.Context(), lease, failures); err == nil {
		t.Fatalf("unavailable configuration commit = %v, want an error", only)
	}
}

// Deleting through Git would ignore the remover's mount check. After a
// refused release, the normal removal retry must prune the Git registration.
func TestDeliveryCheckCleanupRetriesMountedCheckout(t *testing.T) {
	p := newPushRepo(t, nil)
	r := p.r
	lease := testLease("mounted", p.start)
	worktree, cleanup, err := r.checkWorktree(t.Context(), lease, p.start)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(worktree)
	r.layout.mountinfo = func() (string, error) {
		return "27 22 0:21 / " + worktree + " rw - tmpfs tmpfs rw\n", nil
	}
	cleanup()
	if registered := fixtureGit(t, r.layout.mirror(), "worktree", "list", "--porcelain"); !strings.Contains(registered, worktree) {
		t.Fatalf("registration was removed while its checkout was mounted: %s", registered)
	}
	failures := requestOnce(t, r).GetRemovalFailures()
	if len(failures) != 1 || failures[0].GetPath() != dir {
		t.Fatalf("removal failures = %v, want the mounted checkout", failures)
	}
	r.layout.mountinfo = nil
	makeRemovalDue(&r.layout, dir)
	r.layout.drain(t.Context())
	assertRemovalAbsent(t, dir)
	if registered := fixtureGit(t, r.layout.mirror(), "worktree", "list", "--porcelain"); strings.Contains(registered, worktree) {
		t.Fatalf("released checkout remains registered: %s", registered)
	}
}

// A crash leaves the check unit and checkout behind. Adoption may remove the
// checkout only after the old unit has stopped.
func TestDeliveryAdoptionReleasesAbandonedCheckout(t *testing.T) {
	p := newPushRepo(t, nil)
	r := p.r
	lease := testLease("abandoned", p.start)
	worktree, _, err := r.checkWorktree(t.Context(), lease, p.start)
	if err != nil {
		t.Fatal(err)
	}
	name := checkPrefix + lease.GetAttemptId()
	if err := r.units.start(t.Context(), unitSpec{
		Name:    name,
		Dir:     worktree,
		Argv:    []string{"/bin/sh", "-c", "exec sleep 60"},
		Stdin:   os.DevNull,
		Stdout:  filepath.Join(t.TempDir(), "stdout"),
		Stderr:  filepath.Join(t.TempDir(), "stderr"),
		Runtime: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	restarted := testRunner(t, r.cfg)
	restarted.units = r.units
	var checked bool
	restarted.layout.mountinfo = func() (string, error) {
		checked = true
		if state, err := r.units.state(t.Context(), name); err != nil || state.Active {
			return "", fmt.Errorf("check checkout inspected before stop: %+v, %v", state, err)
		}
		return "", nil
	}
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("checkout release bypassed the remover")
	}
	assertRemovalAbsent(t, filepath.Dir(worktree))
	if registered := fixtureGit(t, r.layout.mirror(), "worktree", "list", "--porcelain"); strings.Contains(registered, worktree) {
		t.Fatalf("abandoned checkout remains registered: %s", registered)
	}
}

func (f deliveryFixture) finishPush(t *testing.T) {
	t.Helper()
	if result := onlyReport(t, f.p.r).GetResult(); result != nil {
		t.Fatalf("result became reportable before the push was acknowledged: %v", result)
	}
	syncOnce(t, f.p.r)
	f.p.pushPending(t)
	syncOnce(t, f.p.r)
	waitUntil(t, "passing push acknowledgement", func() bool {
		pushes, err := f.sys.store.Pushes(t.Context(), f.p.lease.GetAttemptId())
		return err == nil && len(pushes) == 1 && pushes[0].Outcome == controlplane.PushMoved
	})
	syncOnce(t, f.p.r)
	if _, updates := f.branch.state(); updates != 1 {
		t.Fatalf("branch was updated %d times, want one", updates)
	}
}

type freshDeliveryHarness struct{ *fake.Harness }

func (h freshDeliveryHarness) Capabilities() agent.Capabilities {
	caps := h.Harness.Capabilities()
	caps.Resume = false
	return caps
}

// Reject starting a fresh turn on a resume-capable holder, sending a resume
// to a harness without that capability, or losing the session on a checked push.
func TestDeliveryResumesLeaseSession(t *testing.T) {
	for _, resume := range []bool{true, false} {
		t.Run(strconv.FormatBool(resume), func(t *testing.T) {
			script := workerScript(deliveryBody, passingCheck, true, "next-session", 7)
			h := fake.New(buildHarnessExecutable(t), script)
			var harness agent.Harness = h.WithResume("previous-session", script)
			if !resume {
				harness = freshDeliveryHarness{h}
			}
			f := startDelivery(t, harness, 3, checkEditedFile, "", deliveryTestOptions{
				resume:      "previous-session",
				resumeBrief: "## Failed checks\n\nGate failed",
			})
			f.round(t)
			f.finishPush(t)
			result := onlyReport(t, f.p.r).GetResult()
			syncOnce(t, f.p.r)
			record, err := f.sys.store.Attempt(t.Context(), f.p.lease.GetAttemptId())
			if err != nil || record.Session != result.GetSession() {
				t.Fatalf("stored session = %q, reported session = %q, error %v", record.Session, result.GetSession(), err)
			}
			if resume {
				if !slices.Equal(f.harness.resumes, []agent.Session{"previous-session"}) ||
					!slices.Equal(f.harness.briefs, []string{"## Failed checks\n\nGate failed"}) ||
					result.GetSession() != "next-session" {
					t.Fatalf("resumes = %v, briefs = %v, result = %v", f.harness.resumes, f.harness.briefs, result)
				}
			} else if len(f.harness.resumes) != 0 || !strings.Contains(f.harness.briefs[0], deliveryBrief) || result.GetSession() != "" {
				t.Fatalf("fresh turn: resumes = %v, briefs = %v, result = %v", f.harness.resumes, f.harness.briefs, result)
			}
		})
	}
}

func readDeliveryFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A model-provided trailer cannot become a push even when the edited files pass.
func TestDeliveryRefusesWorkerTrailers(t *testing.T) {
	script := workerScript(deliveryBody+"\n\nFixes: x", passingCheck, true, "", 7)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 1, checkEditedFile, "")
	f.round(t)
	if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "failed" {
		t.Fatalf("result = %v, want failed", result)
	}
	assertNoPush(t, f.p.r)
}

// Even a mechanically passing worktree must wait for a valid publication
// result. The repair turn belongs to the same round and contributes usage.
func TestDeliveryRepairsPullRequestTextBeforePush(t *testing.T) {
	for _, repairValid := range []bool{true, false} {
		t.Run(fmt.Sprintf("valid repair %t", repairValid), func(t *testing.T) {
			first := workerScript(deliveryBody, passingCheck, true, "repair", 7)
			first = bytes.Replace(first, []byte(`"risks":[]`), []byte(`"risks":["Input contains <!--."]`), 1)
			second := workerScript(deliveryBody, passingCheck, true, "another-turn", 11)
			if !repairValid {
				second = bytes.Replace(second, []byte(`"risks":[]`), []byte(`"risks":["[skip ci]"]`), 1)
			}
			f := startDelivery(t, fake.New(buildHarnessExecutable(t), first).WithResume("repair", second), 1, checkEditedFile, "")
			assertNoPush(t, f.p.r)
			if len(f.harness.briefs) != 2 || !strings.Contains(f.harness.briefs[1], "HTML comment opener") {
				t.Fatalf("repair brief = %v", f.harness.briefs)
			}
			f.round(t)
			if repairValid {
				f.finishPush(t)
			} else {
				assertNoPush(t, f.p.r)
				f.round(t)
			}
			want := "failed"
			if repairValid {
				want = "done"
			}
			result := onlyReport(t, f.p.r).GetResult()
			if result.GetOutcome() != want || result.GetUsage()["model-a"].GetInput() != 18 || len(f.harness.briefs) != 2 {
				t.Fatalf("result = %v with %d turns, want %s with both turns' usage", result, len(f.harness.briefs), want)
			}
			uploadOnce(t, f.p.r)
			evidence, err := f.sys.store.AttemptEvidence(t.Context(), f.p.lease.GetAttemptId())
			if err != nil || repairValid && evidence.Cause != "" ||
				!repairValid && evidence.Cause != apitransport.CauseRefusal {
				t.Fatalf("delivery repair evidence = %+v, %v", evidence, err)
			}
			reports, err := f.sys.store.AttemptRoundFiles(t.Context(), f.p.lease.GetAttemptId())
			if err != nil || repairValid && (len(reports) != 1 || len(reports[1][apitransport.CheckReportName]) == 0) ||
				!repairValid && len(reports) != 0 {
				t.Fatalf("check reports after result repair = %v, error %v", reports, err)
			}
		})
	}
}

// Parsing in patch mode would skip the runner's trailer after either divider.
func TestVerifyDeliveryTrailersAcceptsDividerInBody(t *testing.T) {
	const want = "Attempt-Id: abc"
	dir := testRepo(t).remote
	for _, divider := range []string{"---", "--- a/file"} {
		message := "Subject\n\nBody\n\n" + divider + "\nMore body text.\n\n" + want + "\n"
		if err := verifyDeliveryTrailers(t.Context(), dir, message, want); err != nil {
			t.Errorf("verify message with body line %q: %v", divider, err)
		}
	}
}

func TestVerifyDeliveryTrailersRejectsExtraTrailer(t *testing.T) {
	const want = "Attempt-Id: abc"
	dir := testRepo(t).remote
	if err := verifyDeliveryTrailers(t.Context(), dir, "Subject\n\nBody\n\n"+want+"\n", want); err != nil {
		t.Fatal(err)
	}
	if err := verifyDeliveryTrailers(t.Context(), dir, "Subject\n\nBody\n\nExtra: x\n"+want+"\n", want); err == nil {
		t.Fatal("git parsed an extra trailer, but the message was allowed")
	}
}

// A rerun that ran everything (or retried a non-flake) would receive the
// wrong input. A successful but unrelated rerun must not hide a real failure.
func TestDeliveryRerunsOnlyKnownFlakes(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name   string
		names  []string
		passes bool
	}{
		{"known only", []string{"flake"}, true},
		{"known and real", []string{"flake", "real"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both runs need the ignored dependencies supplied by the target.
			// Fetch also rewrites a tracked file, which the check must see
			// in the candidate's version left by fix.
			const check = `test -f ignored/prepared && test -f ignored/refreshed || exit 2
IFS= read -r source < source
test "$source" = 'from fix' || exit 2
input=
IFS= read -r input || :
if [ -z "$input" ]; then
  cat check-data
  exit 1
fi
test "$input" = '{"only":["flake"]}' || exit 2
printf '%s\n' '{"status":"pass","summary":"green","failures":[]}'`
			script := workerScript(deliveryBody, failureReport(0, tc.names...), false, "", 7)
			f := startDelivery(t, fake.New(bin, script), 1, check, "flake\n", deliveryTestOptions{
				prepare: `: > ignored/prepared`,
				refresh: `: > ignored/refreshed; printf '%s\n' 'from refresh' > source`,
				fix:     `printf '%s\n' 'from fix' > source`,
			})
			f.round(t)
			reports := f.p.r.layout.reportsDir("1", f.p.lease.GetAttemptId())
			if got := readDeliveryFile(t, reports, "check-1-rerun.in"); got != "{\"only\":[\"flake\"]}" {
				t.Fatalf("rerun input = %q", got)
			}
			if tc.passes {
				f.finishPush(t)
				f.repeatUploads(t)
			} else {
				if result := onlyReport(t, f.p.r).GetResult(); result.GetNeed() != "round_limit" || result.GetOutcome() != "stopped" {
					t.Fatalf("result = %v, want a stopped attempt still failing the real check", result)
				}
				assertNoPush(t, f.p.r)
			}
		})
	}
}

// Reset the runner's cursors and replay the same results through the actual
// upload RPC. Attempt and sequence keys must retain the original evidence.
func (f deliveryFixture) repeatUploads(t *testing.T) {
	t.Helper()
	r, id := f.p.r, f.p.lease.GetAttemptId()
	a := r.attempts[id]
	result := onlyReport(t, r).GetResult()
	if result.GetOutcome() != "done" || !result.GetUsageFinal() {
		t.Fatalf("passing rerun result = %v", result)
	}
	a.resultDeferred = true
	uploadOnce(t, r)
	before := f.sys.check(t, id, measures.StateEnded)
	files, err := f.sys.store.AttemptRoundFiles(t.Context(), id)
	if err != nil || len(files) != 1 || !strings.Contains(string(files[1]["report.md"]), "green") {
		t.Fatalf("stored round files = %v, %v", files, err)
	}
	resetUploadCursors(t, r, id)
	restarted := testRunner(t, r.cfg)
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, restarted)
	if err := restarted.recordRoundFiles(id, 1, files[1]); err != nil {
		t.Fatal(err)
	}
	restarted.attempts[id].resultDeferred = true
	uploadOnce(t, restarted)
	if after := f.sys.check(t, id, measures.StateEnded); !reflect.DeepEqual(after, before) {
		t.Fatalf("repeated upload changed result from %+v to %+v", before, after)
	}
	if again, err := f.sys.store.AttemptRoundFiles(t.Context(), id); err != nil || !reflect.DeepEqual(again, files) {
		t.Fatalf("repeated upload changed rounds from %v to %v, %v", files, again, err)
	}
	if !proto.Equal(restarted.attempts[id].result, result) || !restarted.attempts[id].resultUploaded {
		t.Fatal("restart did not replay the recorded result")
	}
}

// A discovery after an edit must publish only a salvage copy. Reject treating
// it as a passing delivery, discarding the edits or reporting before salvage
// is recorded for the next attempt.
func TestDeliveryWorkflowDiscovery(t *testing.T) {
	const workflow = `{"start":"A running system","commands":"tool status","progress":"Status appears","errors":"Retry an unavailable system","end":"Status is visible"}`
	body := rolestest.Implementer(map[string]any{
		"status":     "workflow",
		"summary":    nil,
		"commit":     nil,
		"risks":      nil,
		"decisions":  nil,
		"follow_ups": nil,
		"workflow":   json.RawMessage(workflow),
	})
	script := append(fileEvent(t, 0, "partial", "unfinished\n"), resultScript(t, body)...)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), script), 3, checkEditedFile, "", deliveryTestOptions{
		resultContext: &controlplane.ResultContext{Marked: true, MarkConfigured: true},
	})
	f.round(t)
	id := f.p.lease.GetAttemptId()
	if checks := f.p.r.units.(*processUnits).startCount(checkPrefix + id); checks != 1 {
		t.Fatalf("started %d check units, want only context", checks)
	}
	if got := onlyReport(t, f.p.r).GetResult(); got != nil {
		t.Fatalf("workflow reported before salvage: %v", got)
	}
	syncOnce(t, f.p.r)
	f.p.pushPending(t)
	syncOnce(t, f.p.r)
	waitUntil(t, "salvage acknowledgement", func() bool {
		pushes, err := f.sys.store.Pushes(t.Context(), id)
		return err == nil && len(pushes) == 1 && pushes[0].Kind == controlplane.PushSalvage && pushes[0].Outcome == controlplane.PushHeld
	})
	syncOnce(t, f.p.r)
	if head, updates := f.branch.state(); updates != 0 || head != f.p.start {
		t.Fatalf("delivery branch moved: %s, %d updates", head, updates)
	}
	if got := fixtureGit(t, f.p.remote, "show", f.p.ref()+":partial"); got != "unfinished\n" {
		t.Fatalf("salvaged partial edit = %q", got)
	}
	if got := fixtureGit(t, f.p.worktree, "rev-parse", "HEAD"); strings.TrimSpace(got) != f.p.start {
		t.Fatalf("local checkout advanced to %s", got)
	}
	result := onlyReport(t, f.p.r).GetResult()
	if result.GetOutcome() != "done" || string(result.GetBody()) != body {
		t.Fatalf("workflow result = %v", result)
	}
}

// A stalled salvage must neither hold the renewal lock nor allow the lease
// to be forgotten while its worktree is in use. Stop must cancel the Git call
// before any push or successful result is recorded.
func TestWorkflowSalvageAllowsSyncAndStop(t *testing.T) {
	const workflow = `{"start":"A running system","commands":"tool status","progress":"Status appears","errors":"Retry","end":"Status visible"}`
	body := rolestest.Implementer(map[string]any{
		"status":     "workflow",
		"summary":    nil,
		"commit":     nil,
		"risks":      nil,
		"decisions":  nil,
		"follow_ups": nil,
		"workflow":   json.RawMessage(workflow),
	})
	first := workerScript(deliveryBody, passingCheck, true, "repair", 7)
	second := append(fileEvent(t, 0, "partial", "unfinished\n"), resultScript(t, body)...)
	dir := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(dir, "ready")
	wrapper := fmt.Sprintf(`#!%s
for arg in "$@"; do
    if [ "$arg" = commit-tree ]; then
        touch %q
        exec sleep 60
    fi
done
exec %q "$@"
`, sh, ready, git)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), first).WithResume("repair", second), 1, checkEditedFile, "", deliveryTestOptions{
		resultContext: &controlplane.ResultContext{Marked: true, MarkConfigured: true},
	})
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	uploadOnce(t, f.p.r)
	waitUntil(t, "salvage to reach git commit-tree", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	id := f.p.lease.GetAttemptId()
	synced := make(chan error, 1)
	go func() { synced <- f.p.r.sync(t.Context()) }()
	select {
	case err := <-synced:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sync blocked on salvage")
	}
	if _, err := os.Stat(ready); err != nil || onlyReport(t, f.p.r).GetResult() != nil {
		t.Fatal("salvage reported a result while Git was blocked")
	}
	assertNoPush(t, f.p.r)
	stopping := time.Now()
	if err := f.p.r.receive(t.Context(), &apiv1.SyncResponse{Stop: []string{id}, Acknowledged: []string{id}}); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, f.p.r)
	if time.Since(stopping) > 3*time.Second {
		t.Fatal("stop did not cancel the stalled Git command")
	}
	uploadOnce(t, f.p.r)
	if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "stopped" {
		t.Fatalf("stopped salvage result = %v", result)
	}
	assertNoPush(t, f.p.r)
}

// A successful result with no workflow on marked work would silently skip
// the public route. The delivery validator must use the lease's facts.
func TestDeliveryRequiresMarkedWorkflow(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, hasWorkflow := range []bool{false, true} {
		t.Run(fmt.Sprintf("workflow in force %t", hasWorkflow), func(t *testing.T) {
			f := startDelivery(t, fake.New(bin, workerScript(deliveryBody, passingCheck, true, "", 10)), 1, checkEditedFile, "",
				deliveryTestOptions{resultContext: &controlplane.ResultContext{Marked: true, MarkConfigured: true, HasWorkflow: hasWorkflow}})
			f.round(t)
			if hasWorkflow {
				f.finishPush(t)
				if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "done" {
					t.Fatalf("ordinary delivery result = %v", result)
				}
				return
			}
			if result := onlyReport(t, f.p.r).GetResult(); result.GetOutcome() != "failed" {
				t.Fatalf("missing workflow result = %v", result)
			}
			assertNoPush(t, f.p.r)
			if checks := f.p.r.units.(*processUnits).startCount(checkPrefix + f.p.lease.GetAttemptId()); checks != 1 {
				t.Fatalf("started %d checks, want only context", checks)
			}
		})
	}
}

func TestDeliveryRepairsMissingWorkflowBeforeSalvage(t *testing.T) {
	const workflow = `{"start":"A system","commands":"tool status","progress":"Status appears","errors":"Retry","end":"Status visible"}`
	body := rolestest.Implementer(map[string]any{
		"status":     "workflow",
		"summary":    nil,
		"commit":     nil,
		"risks":      nil,
		"decisions":  nil,
		"follow_ups": nil,
		"workflow":   json.RawMessage(workflow),
	})
	first := workerScript(deliveryBody, passingCheck, true, "repair", 7)
	second := resultScript(t, body)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), first).WithResume("repair", second), 1, checkEditedFile, "",
		deliveryTestOptions{resultContext: &controlplane.ResultContext{Marked: true, MarkConfigured: true}})
	if len(f.harness.briefs) != 2 || !strings.Contains(f.harness.briefs[1], "return status workflow") {
		t.Fatalf("repair briefs = %q", f.harness.briefs)
	}
	f.round(t)
	f.round(t)
	id := f.p.lease.GetAttemptId()
	if checks := f.p.r.units.(*processUnits).startCount(checkPrefix + id); checks != 1 {
		t.Fatalf("started %d checks, want only context", checks)
	}
	syncOnce(t, f.p.r)
	f.p.pushPending(t)
	syncOnce(t, f.p.r)
	waitUntil(t, "salvage acknowledgement", func() bool {
		pushes, err := f.sys.store.Pushes(t.Context(), id)
		return err == nil && len(pushes) == 1 && pushes[0].Kind == controlplane.PushSalvage && pushes[0].Outcome == controlplane.PushHeld
	})
	syncOnce(t, f.p.r)
	result := onlyReport(t, f.p.r).GetResult()
	if result.GetOutcome() != "done" || string(result.GetBody()) != body || result.GetUsage()["model-a"].GetInput() != 20 || !result.GetUsageFinal() {
		t.Fatalf("result = %v, want workflow with both turns' final usage", result)
	}
}

// A stop while the repair waits for the first turn's events must retain the
// original answer and usage without dereferencing an empty job result.
func TestDeliveryLosesLeaseWhileRepairQueued(t *testing.T) {
	first := workerScript(deliveryBody+"\n\nFixes: x", passingCheck, true, "repair", 7)
	second := workerScript(deliveryBody, passingCheck, true, "", 11)
	f := startDelivery(t, fake.New(buildHarnessExecutable(t), first).WithResume("repair", second), 1, checkEditedFile, "")
	r, id := f.p.r, f.p.lease.GetAttemptId()
	if len(f.harness.briefs) != 2 || !r.attempts[id].waitsForEvents() {
		t.Fatal("repair did not wait for the first turn's events")
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Stop: []string{id}, AcceptsTerminalEvents: true})
	uploadOnce(t, r)
	result := onlyReport(t, r).GetResult()
	if result.GetOutcome() != "stopped" || result.GetUsage()["model-a"].GetInput() != 7 || len(result.GetBody()) == 0 {
		t.Fatalf("stopped repair result = %v", result)
	}
	evidence, err := f.sys.store.AttemptEvidence(t.Context(), id)
	if err != nil || evidence.Cause != apitransport.CauseLease {
		t.Fatalf("stopped repair evidence = %+v, %v", evidence, err)
	}
}

// Adoption preserves the stopped delivery outcome used by dispatch while
// retaining the refusal from the completed turn as diagnosis evidence.
func TestAdoptedDeliveryRetainsRefusalWithStoppedOutcome(t *testing.T) {
	bin := buildHarnessExecutable(t)
	second := workerScript(deliveryBody, passingCheck, true, "", 11)
	for _, tc := range []struct {
		name        string
		first       []byte
		commandPath string
	}{
		{
			name:  "commit trailer",
			first: workerScript(deliveryBody+"\n\nFixes: x", passingCheck, true, "repair", 7),
		},
		{
			name:        "environment command",
			first:       environmentStopScript([]string{"bash", "bin/bash"}, "repair", nil),
			commandPath: "need.commands[1]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startDelivery(t, fake.New(bin, tc.first).WithResume("repair", second), 1, checkEditedFile, "")
			id := f.p.lease.GetAttemptId()
			if !f.p.r.attempts[id].waitsForEvents() {
				t.Fatal("repair should still be queued when the runner restarts")
			}
			r := testRunner(t, f.p.r.cfg)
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
			result := onlyReport(t, r).GetResult()
			if result.GetOutcome() != "stopped" || result.GetUsageFinal() || result.GetUsage()["model-a"].GetInput() != 7 {
				t.Fatalf("adopted delivery result = %v, want stopped with the first turn's incomplete usage", result)
			}
			evidence, err := f.sys.store.AttemptEvidence(t.Context(), id)
			if err != nil || evidence.Cause != apitransport.CauseRefusal {
				t.Fatalf("adopted delivery evidence cause = %q, error = %v, want refusal", evidence.Cause, err)
			}
			if tc.commandPath == "" {
				return
			}
			if result.GetNeed() != "" || len(result.GetBody()) != 0 {
				t.Fatalf("adopted delivery retained its environment request: %v", result)
			}
			var reports []apitransport.TerminalReport
			for _, event := range evidence.Events {
				if event.Kind == apitransport.EventTerminal {
					var report apitransport.TerminalReport
					if err := json.Unmarshal(event.Data, &report); err != nil {
						t.Fatal(err)
					}
					reports = append(reports, report)
				}
			}
			if len(reports) != 1 || len(reports[0].Problems) != 1 || reports[0].Problems[0].Path != tc.commandPath {
				t.Fatalf("terminal reports = %+v, want one refusal problem at %s", reports, tc.commandPath)
			}
		})
	}
}

// Adoption must preserve the failed outcome used by dispatch after screening
// a credential from an otherwise valid delivery result.
func TestAdoptedDeliveryPreservesCredentialFailure(t *testing.T) {
	script := workerScript(deliveryBody+" "+signInFixtureValue, passingCheck, true, "", 7)
	result := adoptInterruptedDelivery(t, buildHarnessExecutable(t), "implementer", script, nil)
	if result.GetOutcome() != "failed" || len(result.GetBody()) != 0 || result.GetUsageFinal() {
		t.Fatalf("adopted result has outcome %q, %d body bytes and final usage %t",
			result.GetOutcome(), len(result.GetBody()), result.GetUsageFinal())
	}
}

func TestAdoptedDebuggerFileErrors(t *testing.T) {
	const name = "hand-back.md"
	handBack := rolestest.Debugger(map[string]any{
		"status":    "handed_back",
		"commit":    nil,
		"cause":     nil,
		"ruled_out": nil,
	})
	stopped := rolestest.Debugger(map[string]any{
		"status":    "stopped",
		"commit":    nil,
		"cause":     nil,
		"ruled_out": nil,
		"need": map[string]any{
			"kind":      "environment",
			"missing":   "Test command",
			"commands":  []string{"test"},
			"blocks":    nil,
			"why":       nil,
			"issue":     nil,
			"tried":     nil,
			"state":     nil,
			"concluded": nil,
			"suggest":   nil,
			"category":  nil,
			"steps":     nil,
		},
	})
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name       string
		body       string
		note       string
		unreadable bool
		outcome    string
		wantBody   string
	}{
		{"unreadable hand-back", handBack, "The next step is to reproduce the missing value.", true, "stopped", handBack},
		{"unreadable file with environment request", stopped, "Unused note.", true, "stopped", ""},
		{"sign-in in hand-back", handBack, signInFixtureValue, false, "failed", handBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var beforeAdopt func(string)
			if tc.unreadable {
				if os.Geteuid() == 0 {
					t.Skip("root can read files with mode 000")
				}
				beforeAdopt = func(out string) {
					if err := os.Chmod(filepath.Join(out, name), 0); err != nil {
						t.Fatal(err)
					}
				}
			}
			script := fileResultScript(t, tc.body, name, &tc.note)
			result := adoptInterruptedDelivery(t, bin, "debugger", script, beforeAdopt)
			if result.GetOutcome() != tc.outcome || result.GetNeed() != "" ||
				string(result.GetBody()) != tc.wantBody || result.GetUsageFinal() {
				t.Fatalf("adopted result has outcome %q, need %q, body matches %t and final usage %t",
					result.GetOutcome(), result.GetNeed(), string(result.GetBody()) == tc.wantBody, result.GetUsageFinal())
			}
		})
	}
}

func adoptInterruptedDelivery(t *testing.T, bin, role string, script []byte, beforeAdopt func(string)) *apiv1.AttemptResult {
	t.Helper()
	f := startDelivery(t, fake.New(bin, script).WithSignIn(signInFixturePath),
		1, checkEditedFile, "", deliveryTestOptions{
			role: role,
			configureRunner: func(r *Runner) {
				writeSignInFixture(t, r.cfg.Root, signInFixtureValue)
				// The completed stream survives a failure to save the ended row.
				if _, err := r.db.Exec(`CREATE TRIGGER interrupt_ending BEFORE UPDATE ON attempts
					WHEN NEW.phase = 'ended' BEGIN SELECT RAISE(ABORT, 'interrupted ending'); END`); err != nil {
					t.Fatal(err)
				}
			},
		})
	select {
	case err := <-f.p.r.failures:
		if !strings.Contains(err.Error(), "interrupted ending") {
			t.Fatal(err)
		}
	default:
		t.Fatal("expected interruption before settlement")
	}
	if _, err := f.p.r.db.Exec("DROP TRIGGER interrupt_ending"); err != nil {
		t.Fatal(err)
	}
	if beforeAdopt != nil {
		beforeAdopt(f.p.r.layout.outDir(f.p.lease.GetWorkItem(), f.p.lease.GetAttemptId()))
	}
	r := testRunner(t, f.p.r.cfg)
	if err := r.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	syncOnce(t, r)
	return onlyReport(t, r).GetResult()
}
