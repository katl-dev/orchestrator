package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	washupFile    = "washup.md"
	washupDone    = `{"status":"done","drafts":[],"need":null}`
	washupStopped = `{"status":"stopped","drafts":null,"need":{"kind":"environment","missing":"Test command","blocks":null,"why":null,"issue":null,"commands":["test"],"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"steps":null}}`
)

var washupWork = controlplane.Key{Kind: controlplane.WorkItem, ID: "1"}

// A whitespace-only plan must fail collection before it can be uploaded.
func TestCollectFilesRejectsWhitespaceOnlyPlan(t *testing.T) {
	const body = `{"status":"plan","steps":[{"title":"Use the parser","kind":"planned"}],"risk":[],"need":null}`
	template, err := roles.Load("planner")
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{layout: diskLayout{root: t.TempDir()}}
	a := &attempt{lease: &apiv1.Lease{AttemptId: "a", WorkItem: "1"}}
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
	makeFiles             func(string) error
	breakSignIn           string
	readsUntilSignInBreak int
	spec                  agent.Spec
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
	h.spec = spec
	out, err := testAttemptOutput(h.runner)
	if err != nil {
		return agent.Launch{}, err
	}
	if h.makeFiles != nil {
		if err := os.MkdirAll(out, 0o700); err != nil {
			return agent.Launch{}, err
		}
		if err := h.makeFiles(out); err != nil {
			return agent.Launch{}, err
		}
	}
	spec.Dirs = slices.Clone(spec.Dirs)
	spec.Dirs[1].Path = out
	return h.Harness.Prepare(spec)
}

// Bypassing the collector would report a plan whose file was missing,
// oversized, or a symlink, or report success before the file reached the store.
func TestPlannerCollectsPlanBeforeReportingResult(t *testing.T) {
	const (
		name = "plan.md"
		body = `{"status":"plan","steps":[{"title":"Use the parser","kind":"planned"}],"risk":[],"need":null}`
		plan = "## Use the parser\n\nReuse the existing code.\n"
	)
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		label string
		file  *string
		setup func(string) error
	}{
		{label: "valid", file: new(plan)},
		{label: "missing"},
		{label: "oversized", file: new(strings.Repeat("🌿", field.FileCap+1))},
		{label: "symlink", setup: func(out string) error {
			if err := os.WriteFile(filepath.Join(out, "other.md"), []byte(plan), 0o600); err != nil {
				return err
			}
			return os.Symlink("other.md", filepath.Join(out, name))
		}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &holdRoundFiles{APIClient: sys.client}
			harness := &readFileHarness{
				Harness: fake.New(bin, fileResultScript(t, body, name, tc.file)), makeFiles: tc.setup,
			}
			r := testRunner(t, runnerConfig(t, client, "a-token", harness))
			harness.runner = r
			sys.wantRole(t, washupWork, "planner")
			syncOnce(t, r)
			waitForAttempts(t, r)
			id := onlyReport(t, r).GetAttemptId()
			if spec := harness.spec; spec.Access != agent.ReadOnly || !spec.Web ||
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

func fileEvent(t *testing.T, dir int, name, contents string) []byte {
	t.Helper()
	event, err := json.Marshal(map[string]any{"Kind": "file", "File": map[string]any{
		"Dir": dir, "Path": name, "Contents": contents,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return append(event, '\n')
}

type holdRoundFiles struct {
	apiv1.APIClient
	hold bool
}

func (c *holdRoundFiles) Upload(ctx context.Context, req *apiv1.UploadRequest, opts ...grpc.CallOption) (*apiv1.UploadResponse, error) {
	if c.hold && req.GetRoundFiles() != nil {
		return nil, status.Error(codes.Unavailable, "round files temporarily unavailable")
	}
	return c.APIClient.Upload(ctx, req, opts...)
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
	}{
		{
			name: "character cap and undeclared file", body: washupDone, file: &atCap, outcome: measures.OutcomeDone,
			makeFiles: func(out string) error {
				return os.WriteFile(filepath.Join(out, "undeclared.md"), []byte(signInFixtureValue), 0o600)
			},
		},
		{name: "above character cap", body: washupDone, file: new(atCap + "🌿"), outcome: measures.OutcomeFailed},
		{name: "missing required file", body: washupDone, outcome: measures.OutcomeFailed},
		{
			name: "invalid UTF-8", body: washupDone, outcome: measures.OutcomeFailed,
			makeFiles: func(out string) error {
				return os.WriteFile(filepath.Join(out, washupFile), []byte{0xff}, 0o600)
			},
		},
		{
			name: "symlink inside output", body: washupDone, outcome: measures.OutcomeFailed,
			makeFiles: func(out string) error {
				if err := os.WriteFile(filepath.Join(out, "sibling.md"), []byte("report"), 0o600); err != nil {
					return err
				}
				return os.Symlink("sibling.md", filepath.Join(out, washupFile))
			},
		},
		{
			name: "FIFO", body: washupDone, outcome: measures.OutcomeFailed,
			makeFiles: func(out string) error {
				return unix.Mkfifo(filepath.Join(out, washupFile), 0o600)
			},
		},
		{name: "invalid document", body: `{"status":"done"}`, file: new("report"), outcome: measures.OutcomeFailed},
		{name: "stopped", body: washupStopped, outcome: measures.OutcomeStopped, need: "environment"},
		{name: "present when forbidden", body: washupStopped, file: new("report"), outcome: measures.OutcomeFailed},
		{name: "sign-in in document", body: secretBody, file: new("report"), outcome: measures.OutcomeFailed, matches: 2, clean: true},
		{name: "raw sign-in in file", body: washupDone, file: new(signInFixtureValue), outcome: measures.OutcomeFailed, matches: 1},
		{
			name: "base64 sign-in in file", body: washupDone, file: new(base64.StdEncoding.EncodeToString([]byte(signInFixtureValue))),
			outcome: measures.OutcomeFailed, matches: 1,
		},
		{name: "file scan error", body: washupDone, file: new("report"), breakSignIn: true, outcome: measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			client := &holdRoundFiles{APIClient: sys.client}
			harness := &readFileHarness{
				Harness:   fake.New(bin, fileResultScript(t, tc.body, washupFile, tc.file)).WithSignIn(signInFixturePath),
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
				result.Usage["model-a"].Input != 13 || !result.UsageFinal {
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
