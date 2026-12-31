package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

const signInFixtureValue = "fixture-signin-???~ with symbols/+&"

var signInFixturePath = filepath.Join(sandboxlayout.HomeDir, ".test", "signin")

func writeSignInFixture(t *testing.T, root, value string) {
	t.Helper()
	dir := filepath.Join(root, "signin", "test", ".test")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "signin"), []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func scriptedFile(t *testing.T, script []byte, path, text string, deleteFile bool) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := json.NewEncoder(&data).Encode(map[string]any{
		"Kind": "file",
		"File": map[string]any{"Dir": 0, "Path": path, "Contents": text, "Delete": deleteFile},
	}); err != nil {
		t.Fatal(err)
	}
	return append(data.Bytes(), script...)
}

func signInRoundReport(t *testing.T, f deliveryFixture) string {
	t.Helper()
	rounds, err := f.p.r.pendingRoundFiles(f.p.lease.GetAttemptId())
	if err != nil || len(rounds) != 1 {
		t.Fatalf("pending reports = %d, %v, want first failed round", len(rounds), err)
	}
	assertNoPush(t, f.p.r)
	return string(rounds[0].GetFiles()["report.md"])
}

// Reject raw-only and alignment-zero-only scans. The passing fix also rejects
// a scan of the entire tree, which would keep finding the unchanged base file.
func TestDeliveryScansSignInBeforePush(t *testing.T) {
	bin := buildHarnessExecutable(t)
	value := signInFixtureValue
	tests := []struct {
		name string
		text string
	}{
		{"raw", value},
		{"base64", base64.StdEncoding.EncodeToString([]byte(value))},
		{"base64-offset-one", base64.StdEncoding.EncodeToString([]byte("x" + value + "suffix"))},
		{"base64-offset-two", base64.StdEncoding.EncodeToString([]byte("xy" + value + "suffix"))},
		{"base64url", base64.URLEncoding.EncodeToString([]byte(value))},
		{"query-escaped", url.QueryEscape(value)},
		{"path-escaped", url.PathEscape(value)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first := scriptedFile(t, workerScript(deliveryBody, passingCheck, true, "fix", 7),
				"changed file.txt", "first line\n"+test.text+"\n", false)
			fix := scriptedFile(t, workerScript(deliveryBody, passingCheck, true, "", 11),
				"changed file.txt", "", true)
			h := fake.New(bin, first).WithResume("fix", fix).WithSignIn(signInFixturePath)
			f := startDelivery(t, h, 2, checkEditedFile, "", deliveryTestOptions{
				baseFiles: map[string]string{"unchanged": value},
				configure: func(cfg *Config) { writeSignInFixture(t, cfg.Root, value) },
			})
			report := signInRoundReport(t, f)
			if !strings.Contains(report, "credential scan could not run.") ||
				!strings.Contains(report, "changed file.txt:2: contains the model sign-in") {
				t.Fatalf("round report did not locate the match: %q", report)
			}
			for _, form := range tests {
				if strings.Contains(report, form.text) {
					t.Fatalf("round report disclosed the %s fixture", form.name)
				}
			}
			req, err := f.p.r.request()
			if err != nil {
				t.Fatal(err)
			}
			if count := req.GetCredentialMatches()[credentialPush]; count == 0 {
				t.Fatal("push match was not counted")
			}
			f.round(t)
			if count := f.p.r.units.(*processUnits).startCount(unitPrefix + f.p.lease.GetAttemptId()); count != 2 {
				t.Fatalf("started %d turns, want the original and a fix", count)
			}
			result := f.p.r.attempts[f.p.lease.GetAttemptId()].result
			if result.GetOutcome() != "done" {
				t.Fatalf("fix with unchanged base file yielded %v", result)
			}
			var pushes int
			if err := f.p.r.db.QueryRow("SELECT count(*) FROM pushes").Scan(&pushes); err != nil || pushes != 1 {
				t.Fatalf("fix push intents = %d, %v, want one", pushes, err)
			}
		})
	}
}

// A blob-only scan would miss a credential used as the commit body.
func TestDeliveryScansCommitMessageForSignIn(t *testing.T) {
	h := fake.New(buildHarnessExecutable(t), workerScript(signInFixtureValue, passingCheck, true, "", 7)).
		WithSignIn(signInFixturePath)
	f := startDelivery(t, h, 1, checkEditedFile, "", deliveryTestOptions{
		configure: func(cfg *Config) { writeSignInFixture(t, cfg.Root, signInFixtureValue) },
	})
	report := signInRoundReport(t, f)
	if !strings.Contains(report, "commit message:3: contains the model sign-in") ||
		strings.Contains(report, signInFixtureValue) {
		t.Fatal("round report did not safely locate the match in the commit message")
	}
}

const signInTestRefresh = `if [ -f refresh-data ]; then
  cat refresh-data >&2
  exit 1
fi`

// Reject raw-only scanning and a scrub limited to the outbox. Both resumed
// turns and fresh turns with a mechanical handover must get the safe report.
func TestDeliveryScreensSignInInRoundReport(t *testing.T) {
	bin := buildHarnessExecutable(t)
	value := signInFixtureValue
	standard := base64.StdEncoding.EncodeToString([]byte(value))
	query := url.QueryEscape(value)
	forms := []string{value, standard, base64.URLEncoding.EncodeToString([]byte(value)), query, url.PathEscape(value)}
	for _, tc := range []struct {
		name, text, form string
		session          agent.Session
	}{
		{"raw", value, "raw", "fix"},
		{"base64", standard, "base64", "fix"},
		{"percent-encoded", query, "percent-encoded", "fix"},
		{"mechanical-handover", value, "raw", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := scriptedFile(t, workerScript(deliveryBody, passingCheck, true, string(tc.session), 7),
				"refresh-data", "first line\n"+tc.text+"\n", false)
			h := fake.New(bin, first).WithSignIn(signInFixturePath)
			if tc.session != "" {
				fix := scriptedFile(t, workerScript(deliveryBody, passingCheck, true, "", 11), "refresh-data", "", true)
				h = h.WithResume(tc.session, fix)
			}
			f := startDelivery(t, h, 2, checkEditedFile, "", deliveryTestOptions{
				refresh:   signInTestRefresh,
				configure: func(cfg *Config) { writeSignInFixture(t, cfg.Root, value) },
			})
			assertScreened := func(location, report string) {
				t.Helper()
				for _, form := range forms {
					if strings.Contains(report, form) {
						t.Fatalf("%s disclosed the sign-in fixture", location)
					}
				}
				if !strings.Contains(report, "refresh report:3: contains the model sign-in ("+tc.form+")") ||
					!strings.Contains(report, "The report of refresh was withheld.") {
					t.Errorf("%s did not locate the match and explain why the report was withheld", location)
				}
			}
			assertScreened("pending report", signInRoundReport(t, f))
			req, err := f.p.r.request()
			if err != nil {
				t.Fatal(err)
			}
			if count := req.GetCredentialMatches()[credentialResult]; count == 0 {
				t.Fatal("round report match was not counted")
			}
			f.round(t)
			id := f.p.lease.GetAttemptId()
			rounds, err := f.sys.store.AttemptRoundFiles(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			assertScreened("uploaded report", string(rounds[1]["report.md"]))
			if len(f.harness.briefs) != 2 {
				t.Fatalf("prepared %d briefs, want two", len(f.harness.briefs))
			}
			brief := f.harness.briefs[1]
			assertScreened("fix brief", brief)
			if tc.session == "" && !strings.Contains(brief, "## Mechanical handover") {
				t.Error("fresh turn brief did not include the mechanical handover")
			}
			f.round(t)
			if tc.session != "" {
				result := f.p.r.attempts[id].result
				if result.GetOutcome() != string(measures.OutcomeDone) {
					t.Fatalf("fix round yielded %v, want done", result)
				}
			}
		})
	}
}

// Reject replacing all failure reports whenever the harness has a sign-in.
func TestDeliveryPreservesRoundReportWithoutSignInMatch(t *testing.T) {
	const diagnostic = "missing dependency\n"
	script := scriptedFile(t, workerScript(deliveryBody, passingCheck, true, "", 7), "refresh-data", diagnostic, false)
	h := fake.New(buildHarnessExecutable(t), script).WithSignIn(signInFixturePath)
	f := startDelivery(t, h, 1, checkEditedFile, "", deliveryTestOptions{
		refresh:   signInTestRefresh,
		configure: func(cfg *Config) { writeSignInFixture(t, cfg.Root, signInFixtureValue) },
	})
	f.round(t)
	rounds, err := f.sys.store.AttemptRoundFiles(t.Context(), f.p.lease.GetAttemptId())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(rounds[1]["report.md"]), target.RenderError("refresh", diagnostic); got != want {
		t.Fatalf("report = %q, want %q", got, want)
	}
	req, err := f.p.r.request()
	if err != nil {
		t.Fatal(err)
	}
	if count := req.GetCredentialMatches()[credentialResult]; count != 0 {
		t.Fatalf("report matches = %d, want zero", count)
	}
}

// A passing check must not keep its commit or report if scanning failed.
func TestScreenRoundReportFailsClosed(t *testing.T) {
	r := &Runner{}
	err := errors.New("could not recover the sign-in declaration")
	a := &attempt{signIn: attemptSignIn{err: err}}
	outcome := r.screenRoundReport(a, 1, checkOutcome{operation: "check", commit: "candidate", report: "original report"})
	if !outcome.failed || outcome.commit != "" {
		t.Fatal("round remained publishable after a scan error")
	}
	if outcome.report != target.RenderError("credential scan", err.Error()) {
		t.Error("round report was not replaced by the scan error")
	}
	wantFailure := roundFailure{operation: "credential scan: scan failed", diagnostic: sha256.Sum256([]byte(err.Error()))}
	if outcome.failure != wantFailure {
		t.Errorf("failure = %+v, want %+v", outcome.failure, wantFailure)
	}
}

type signInTestClient struct {
	apiv1.APIClient
	t        *testing.T
	redacted bool
}

func (c *signInTestClient) check(message proto.Message) {
	c.t.Helper()
	data, err := proto.Marshal(message)
	if err != nil {
		c.t.Fatal(err)
	}
	if bytes.Contains(data, []byte(signInFixtureValue)) {
		c.t.Fatal("request disclosed the sign-in fixture")
	}
}

func (c *signInTestClient) Sync(ctx context.Context, req *apiv1.SyncRequest, opts ...grpc.CallOption) (*apiv1.SyncResponse, error) {
	c.check(req)
	return c.APIClient.Sync(ctx, req, opts...)
}

func (c *signInTestClient) Upload(ctx context.Context, req *apiv1.UploadRequest, opts ...grpc.CallOption) (*apiv1.UploadResponse, error) {
	c.check(req)
	for _, e := range req.GetEvents().GetEvents() {
		if e.GetKind() == "result" {
			if string(e.GetData()) != `{"Kind":"result","Redacted":"credential"}` {
				c.t.Fatal("result event was not redacted")
			}
			c.redacted = true
		}
	}
	return c.APIClient.Upload(ctx, req, opts...)
}

// A result-only scrub would still send the original structured event.
// This result's summary is sensitive while its candidate commit is clean.
func TestDeliveryScreensSignInInResult(t *testing.T) {
	bin := buildHarnessExecutable(t)
	script := workerScript(deliveryBody, passingCheck, true, "", 7)
	script = bytes.Replace(script, []byte("Update the tested file."), []byte(signInFixtureValue), 1)
	h := fake.New(bin, script).WithSignIn(signInFixturePath)
	var client *signInTestClient
	f := startDelivery(t, h, 1, checkEditedFile, "", deliveryTestOptions{
		configure: func(cfg *Config) {
			writeSignInFixture(t, cfg.Root, signInFixtureValue)
			client = &signInTestClient{APIClient: cfg.Client, t: t}
			cfg.Client = client
		},
	})
	f.round(t)
	assertNoPush(t, f.p.r)
	id := f.p.lease.GetAttemptId()
	result := f.p.r.attempts[id].result
	if result.GetOutcome() != "failed" || len(result.GetBody()) != 0 || result.GetUsage()["model-a"].GetInput() != 7 {
		t.Fatal("stored result did not retain only the failed outcome and usage")
	}
	req, err := f.p.r.request()
	if err != nil {
		t.Fatal(err)
	}
	if count := req.GetCredentialMatches()[credentialResult]; count != 2 {
		t.Fatalf("result matches = %d, want result and decoded event", count)
	}
	syncOnce(t, f.p.r)
	if !client.redacted {
		t.Fatal("no redacted result event was uploaded")
	}
	record, err := f.sys.store.Attempt(t.Context(), id)
	if err != nil || record.Outcome != measures.OutcomeFailed || len(record.Result) != 0 {
		t.Fatalf("control plane did not receive the sanitized failure (error %v)", err)
	}
}

// A start-only read misses the refreshed value. Keeping only the current
// value also misses a sign-in the attempt read before its refresh.
func TestDeliveryScansRewrittenSignIn(t *testing.T) {
	bin := buildHarnessExecutable(t)
	release := filepath.Join(t.TempDir(), "release")
	newValue := "rewritten-signin-fixture-3da9"
	script := scriptedFile(t, workerScript(deliveryBody, passingCheck, true, "", 7),
		"leaked.txt", signInFixtureValue+"\n"+newValue+"\n", false)
	script = scriptedFile(t, script, "ready", "ready", false)
	h := fake.New(bin, script).WithSignIn(signInFixturePath).WithPause(1, release)
	f := startDelivery(t, h, 1, checkEditedFile, "", deliveryTestOptions{
		configure: func(cfg *Config) { writeSignInFixture(t, cfg.Root, signInFixtureValue) },
		afterGrant: func(r *Runner, _ string) {
			waitUntil(t, "fake harness ready before refresh", func() bool {
				_, err := os.Stat(filepath.Join(r.layout.worktree("1"), "ready"))
				return err == nil
			})
			writeSignInFixture(t, r.cfg.Root, newValue)
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	})
	report := signInRoundReport(t, f)
	for _, location := range []string{"leaked.txt:1:", "leaked.txt:2:"} {
		if !strings.Contains(report, location+" contains the model sign-in") {
			t.Fatalf("round report did not locate %s", location)
		}
	}
	if strings.Contains(report, signInFixtureValue) || strings.Contains(report, newValue) {
		t.Fatal("round report disclosed a sign-in fixture")
	}
}

func TestSignInBase64Matcher(t *testing.T) {
	value := signInFixtureValue
	s := attemptSignIn{values: map[string]struct{}{value: {}}}
	patterns, err := s.patterns()
	if err != nil {
		t.Fatal(err)
	}
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
		for _, prefix := range []string{"", "x", "xy"} {
			stream := encoding.EncodeToString([]byte(prefix + value + "arbitrary suffix"))
			if got := scanText(patterns, []byte("line one\n"+stream)); len(got) == 0 || got[0].line != 2 {
				t.Errorf("base64 stream at offset %d gave matches %+v on line 2", len(prefix), got)
			}
		}
	}
	unrelated := base64.StdEncoding.EncodeToString([]byte("ordinary text without a match"))
	if got := scanText(patterns, []byte(unrelated)); len(got) != 0 {
		t.Errorf("unrelated base64 matched: %+v", got)
	}
}
