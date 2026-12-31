package runner

import (
	"bytes"
	"context"
	"io/fs"
	"maps"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
)

const pushTestAttempt = "0123456789abcdef0123456789abcdef"

// pushRepo is a bare remote with a main branch and a runner whose mirror and
// worktree hold the commits it pushes.
type pushRepo struct {
	remote, source, worktree, start string
	r                               *Runner
	lease                           *apiv1.Lease
}

func newPushRepo(t *testing.T, configure func(*Config)) *pushRepo {
	t.Helper()
	repo := testRepo(t)
	p := &pushRepo{remote: repo.remote, source: repo.source, start: repo.main}

	cfg := Config{Root: t.TempDir()}
	if configure != nil {
		configure(&cfg)
	}
	if cfg.Remote == "" {
		cfg.Remote = p.remote
	}
	p.r = testRunner(t, cfg)
	p.r.pushProtocols = []string{"file", "http", "https"}
	if err := p.r.layout.ensureMirror(t.Context(), p.remote); err != nil {
		t.Fatal(err)
	}
	var err error
	if p.worktree, err = p.r.layout.ensureWorktree(t.Context(), "1", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	p.lease = &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: pushTestAttempt, Generation: 4, WorkItem: "1", StartHead: p.start}
	return p
}

// commit adds a commit to the attempt's worktree, which shares the mirror's objects.
func (p *pushRepo) commit(t *testing.T, message string) string {
	t.Helper()
	fixtureGit(t, p.worktree, "commit", "--allow-empty", "-m", message)
	return strings.TrimSpace(fixtureGit(t, p.worktree, "rev-parse", "HEAD"))
}

func (p *pushRepo) ref() string { return attemptRef("1", p.lease.GetAttemptId()) }

// remoteRefs returns every ref the remote holds.
func (p *pushRepo) remoteRefs(t *testing.T) map[string]string {
	t.Helper()
	refs := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(fixtureGit(t, p.remote, "for-each-ref", "--format=%(objectname) %(refname)")), "\n") {
		hash, name, _ := strings.Cut(line, " ")
		refs[name] = hash
	}
	return refs
}

func (p *pushRepo) giveToken(t *testing.T, token string, left time.Duration) {
	t.Helper()
	response := &apiv1.SyncResponse{PushToken: &apiv1.PushToken{Token: token, TimeLeftMillis: left.Milliseconds()}}
	if err := p.r.receive(t.Context(), response); err != nil {
		t.Fatal(err)
	}
}

func (p *pushRepo) pushPending(t *testing.T) {
	t.Helper()
	if err := p.r.pushPending(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (p *pushRepo) ack(t *testing.T, number int64, moved bool) {
	t.Helper()
	response := &apiv1.SyncResponse{PushesAcknowledged: []*apiv1.PushAck{{AttemptId: p.lease.GetAttemptId(), Number: number, Moved: moved}}}
	if err := p.r.receive(t.Context(), response); err != nil {
		t.Fatal(err)
	}
}

func reportedNumbers(reports []*apiv1.PushReport) []int64 {
	var numbers []int64
	for _, report := range reports {
		numbers = append(numbers, report.GetNumber())
	}
	return numbers
}

func TestPushesGoToTheAttemptRefAndNothingElse(t *testing.T) {
	p := newPushRepo(t, nil)
	// The remote moves on after the mirror was cloned. A push that went
	// through the mirror's origin would push every ref and undo this.
	fixtureGit(t, p.source, "commit", "--allow-empty", "-m", "newer main")
	fixtureGit(t, p.source, "push", p.remote, "HEAD:refs/heads/main")
	fixtureGit(t, p.source, "push", p.remote, "HEAD:refs/heads/other")
	before := p.remoteRefs(t)

	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	if request := requestOnce(t, p.r); !request.GetPushWanted() || len(request.GetPushes()) != 0 {
		t.Fatalf("request with an intent and no token = wanted %v, pushes %v, want a request for a token", request.GetPushWanted(), request.GetPushes())
	}
	p.pushPending(t)
	if _, pushed := p.remoteRefs(t)[p.ref()]; pushed {
		t.Fatal("pushed without a token")
	}

	p.giveToken(t, "token", time.Hour)
	if request := requestOnce(t, p.r); request.GetPushWanted() {
		t.Fatal("asked for a token while holding one with an hour left")
	}
	// Both rounds are queued before the control plane has heard of either.
	two := p.commit(t, "two")
	if err := p.r.push(p.lease, two, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)

	want := maps.Clone(before)
	want[p.ref()] = two
	if got := p.remoteRefs(t); !maps.Equal(got, want) {
		t.Fatalf("remote refs = %v, want %v: only the attempt ref may change", got, want)
	}

	// Round 2 is reported only once round 1 has an answer, and it replaces the
	// commit the branch was then moved to. Reporting both at once would have
	// the control plane hold round 1 as superseded and fail round 2's compare.
	reports := requestOnce(t, p.r).GetPushes()
	if len(reports) != 1 {
		t.Fatalf("reports = %v, want only push 1 while it is unacknowledged", reports)
	}
	if report := reports[0]; report.GetNumber() != 1 || report.GetCommit() != one || report.GetReplaces() != p.start ||
		report.GetKind() != "passing" || report.GetGeneration() != 4 || report.GetAttemptId() != p.lease.GetAttemptId() {
		t.Fatalf("report = %v, want push 1 of %s replacing the start head %s", report, one, p.start)
	}
	p.ack(t, 1, true)
	p.ack(t, 1, true) // An acknowledgement is final.
	reports = requestOnce(t, p.r).GetPushes()
	if len(reports) != 1 || reports[0].GetNumber() != 2 || reports[0].GetCommit() != two || reports[0].GetReplaces() != one {
		t.Fatalf("reports after acknowledging push 1 = %v, want push 2 replacing %s", reports, one)
	}
}

// An older runner.db has pushes with no identity row. An inner join would
// silently drop them, and changing the pushes schema would break reopening.
func TestPushReportsFromLegacyRunnerDB(t *testing.T) {
	p := newPushRepo(t, nil)
	old := p.commit(t, "before recording environments")
	if err := p.r.push(p.lease, old, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.giveToken(t, "token", time.Hour)
	p.pushPending(t)
	if _, err := p.r.db.Exec("DROP TABLE push_environments"); err != nil {
		t.Fatal(err)
	}
	if err := p.r.db.Close(); err != nil {
		t.Fatal(err)
	}
	previous := p.r
	p.r = testRunner(t, previous.cfg)
	p.r.pushProtocols = previous.pushProtocols
	if reports := requestOnce(t, p.r).GetPushes(); len(reports) != 1 ||
		reports[0].GetNumber() != 1 || reports[0].GetCommit() != old || reports[0].GetEnvironment() != "" {
		t.Fatalf("legacy reports = %v, want push 1 of %s with no identity", reports, old)
	}
	p.ack(t, 1, true)

	next := p.commit(t, "after recording environments")
	const environment = "checked-shell"
	a := &attempt{lease: p.lease, phase: started}
	if err := p.r.finishPassingPush(a, next, environment, &apiv1.AttemptResult{Outcome: "done"}); err != nil {
		t.Fatal(err)
	}
	p.giveToken(t, "token", time.Hour)
	p.pushPending(t)
	if reports := requestOnce(t, p.r).GetPushes(); len(reports) != 1 ||
		reports[0].GetNumber() != 2 || reports[0].GetCommit() != next ||
		reports[0].GetReplaces() != old || reports[0].GetEnvironment() != environment {
		t.Fatalf("new reports = %v, want push 2 of %s replacing %s with environment %s", reports, next, old, environment)
	}
}

func TestPushWaitsWhenTheRefHoldsSomethingElse(t *testing.T) {
	p := newPushRepo(t, nil)
	p.giveToken(t, "token", time.Hour)
	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)
	p.ack(t, 1, true)

	// Another holder overwrites the attempt ref. Pushing over it would hide
	// that, so the push stays an intent and is not reported.
	fixtureGit(t, p.source, "commit", "--allow-empty", "-m", "foreign")
	foreign := strings.TrimSpace(fixtureGit(t, p.source, "rev-parse", "HEAD"))
	fixtureGit(t, p.source, "push", "--force", p.remote, foreign+":"+p.ref())
	two := p.commit(t, "two")
	if err := p.r.push(p.lease, two, pushPassing); err != nil {
		t.Fatal(err)
	}
	// Another attempt on the same runner has its own ref and its own push.
	other := &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "0fffffffffffffffffffffffffffffff", Generation: 1, WorkItem: "2", StartHead: p.start}
	if err := p.r.push(other, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)
	if got := p.remoteRefs(t)[p.ref()]; got != foreign {
		t.Fatalf("attempt ref = %s, want the other holder's %s untouched", got, foreign)
	}
	if got := p.remoteRefs(t)[attemptRef("2", other.GetAttemptId())]; got != one {
		t.Fatalf("other attempt's ref = %q, want %s: one overwritten ref must not stop other pushes", got, one)
	}
	request := requestOnce(t, p.r)
	if got := reportedNumbers(request.GetPushes()); !slices.Equal(got, []int64{1}) || request.GetPushes()[0].GetAttemptId() != other.GetAttemptId() {
		t.Fatalf("reports = %v, want only the other attempt's push", request.GetPushes())
	}
	if request.GetPushWanted() {
		t.Fatal("a ref held by another writer made the runner drop a token that works")
	}

	// Once the ref is back at the commit the runner last pushed, it proceeds.
	fixtureGit(t, p.worktree, "push", "--force", p.remote, one+":"+p.ref())
	p.pushPending(t)
	if got := p.remoteRefs(t)[p.ref()]; got != two {
		t.Fatalf("attempt ref = %s, want %s", got, two)
	}
}

func TestRefusedPushWaitsForSyncWhileAnotherAttemptPushes(t *testing.T) {
	p := newPushRepo(t, nil)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	// Reject one attempt and leave its ref as expected. Count push attempts
	// so a rejected retry cannot pass by leaving the same remote state.
	hook := "#!" + sh + "\ncase \"$1\" in\n" + p.ref() + ") echo refused >> push-refusals; exit 1;;\nesac\n"
	if err := os.WriteFile(filepath.Join(p.remote, "hooks", "update"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	p.giveToken(t, "token", time.Hour)
	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	waitFor(t, p.r.pushWake)
	p.pushPending(t)
	if !requestOnce(t, p.r).GetPushWanted() {
		t.Fatal("a refused push did not request a fresh token")
	}

	other := &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "ffffffffffffffffffffffffffffffff", Generation: 1, WorkItem: "2", StartHead: p.start}
	if err := p.r.push(other, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	waitFor(t, p.r.pushWake)
	p.pushPending(t)
	if got := p.remoteRefs(t)[attemptRef("2", other.GetAttemptId())]; got != one {
		t.Fatalf("the other attempt pushed %q, want %s", got, one)
	}
	refusals := filepath.Join(p.remote, "push-refusals")
	if log, err := os.ReadFile(refusals); err != nil || string(log) != "refused\n" {
		t.Fatalf("pushes before sync = (%q, %v), want one refusal", log, err)
	}

	receiveOnce(t, p.r, &apiv1.SyncResponse{})
	waitFor(t, p.r.pushWake)
	p.pushPending(t)
	if log, err := os.ReadFile(refusals); err != nil || string(log) != "refused\nrefused\n" {
		t.Fatalf("pushes after sync = (%q, %v), want the retry", log, err)
	}
}

func TestPushAlreadyOnTheRemoteCountsAsPushed(t *testing.T) {
	p := newPushRepo(t, nil)
	p.giveToken(t, "token", time.Hour)
	one := p.commit(t, "one")
	// The runner stopped after git accepted the push and before it wrote that down.
	fixtureGit(t, p.worktree, "push", p.remote, one+":"+p.ref())
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)
	if reports := requestOnce(t, p.r).GetPushes(); len(reports) != 1 || reports[0].GetCommit() != one {
		t.Fatalf("reports = %v, want the repeated push reported", reports)
	}
}

func TestPushNumbersAndReplacedHeads(t *testing.T) {
	p := newPushRepo(t, nil)
	p.giveToken(t, "token", time.Hour)
	c1, c2, c3, c4 := p.commit(t, "1"), p.commit(t, "2"), p.commit(t, "3"), p.commit(t, "4")
	push := func(commit, kind string) {
		t.Helper()
		if err := p.r.push(p.lease, commit, kind); err != nil {
			t.Fatal(err)
		}
	}
	push(c1, pushPassing)
	push(c1, pushPassing) // A repeated call adds nothing.
	push(c2, pushPassing)
	push(c3, pushPassing)
	push(c4, pushSalvage)
	p.pushPending(t)

	// Each report waits for the one before it and replaces the commit the
	// latest acknowledged move put the branch at.
	step := func(wantNumber int64, wantCommit, wantReplaces, wantKind string) {
		t.Helper()
		reports := requestOnce(t, p.r).GetPushes()
		if len(reports) != 1 || reports[0].GetNumber() != wantNumber || reports[0].GetCommit() != wantCommit ||
			reports[0].GetReplaces() != wantReplaces || reports[0].GetKind() != wantKind {
			t.Fatalf("reports = %v, want push %d of %s replacing %s", reports, wantNumber, wantCommit, wantReplaces)
		}
	}
	step(1, c1, p.start, pushPassing)
	p.ack(t, 1, true)
	step(2, c2, c1, pushPassing)
	p.ack(t, 2, false) // The branch did not move to c2: the next round replaces c1.
	step(3, c3, c1, pushPassing)
	p.ack(t, 3, true)
	step(4, c4, c3, pushSalvage)
	p.ack(t, 4, false)
	if reports := requestOnce(t, p.r).GetPushes(); len(reports) != 0 {
		t.Fatalf("reports after the last acknowledgement = %v, want none", reports)
	}

	if err := p.r.push(&apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "../x", WorkItem: "1"}, c1, pushPassing); err == nil {
		t.Fatal("recorded a push for an attempt ID that is not a path component")
	}
	if err := p.r.push(p.lease, c1, "force"); err == nil {
		t.Fatal("recorded a push of an unknown kind")
	}
}

func TestPushIgnoresGitConfigurationThatAddsRefsOrChangesTheTransport(t *testing.T) {
	p := newPushRepo(t, nil)
	p.giveToken(t, "token", time.Hour)
	// A reachable annotated tag the remote lacks, with follow-tags on in the
	// mirror's own configuration: a push that honoured it would create the tag.
	fixtureGit(t, p.worktree, "tag", "-a", "-m", "release", "v1", p.start)
	fixtureGit(t, p.r.layout.mirror(), "config", "push.followTags", "true")
	// A user configuration that rewrites the remote to a transport the
	// runner's credential does not cover.
	marker := filepath.Join(t.TempDir(), "ssh-used")
	script := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(t.TempDir(), "gitconfig")
	rewrite := "[url \"ssh://git@127.0.0.1/\"]\n\tinsteadOf = " + p.remote + "\n[core]\n\tsshCommand = " + script + "\n"
	if err := os.WriteFile(global, []byte(rewrite), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_SSH_COMMAND", script)

	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)
	refs := p.remoteRefs(t)
	if refs[p.ref()] != one {
		t.Fatalf("attempt ref = %q, want %s pushed to the configured remote", refs[p.ref()], one)
	}
	if _, tagged := refs["refs/tags/v1"]; tagged {
		t.Fatal("the push added a tag to the explicit refspec")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the push used SSH")
	}
}

func TestPushRefusesTransportsOtherThanTheRunnersOwn(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ssh-used")
	script := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", script)
	p := newPushRepo(t, func(cfg *Config) { cfg.Remote = "ssh://git@127.0.0.1/o/r.git" })
	p.r.pushProtocols = []string{"https"}
	p.giveToken(t, "token", time.Hour)
	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a push to an SSH remote ran with the machine's SSH identity")
	}
	if reports := requestOnce(t, p.r).GetPushes(); len(reports) != 0 {
		t.Fatalf("reports = %v, want none for a push that did not happen", reports)
	}
}

func TestStalledGitIsAbandonedWithItsChildren(t *testing.T) {
	// A git whose child keeps the output pipes open after git itself is gone.
	dir := t.TempDir()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + sh + "\nsleep 60 &\nsleep 60\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := runGit(ctx, "push"); err == nil {
		t.Fatal("a stalled git succeeded")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("git held the runner for %v past its deadline", elapsed)
	}
}

func TestRequestKeepsPushReportsWithinTheTransportLimit(t *testing.T) {
	p := newPushRepo(t, nil)
	p.giveToken(t, "token", time.Hour)
	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)

	// An ended attempt whose result alone nearly fills a request.
	lease := &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "ffffffffffffffffffffffffffffffff", Generation: 1, WorkItem: "9"}
	result := &apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "done"}
	p.r.attempts[lease.GetAttemptId()] = &attempt{lease: lease, phase: ended, result: result}
	withPush := requestOnce(t, p.r)
	pushBytes := proto.Size(&apiv1.SyncRequest{Pushes: withPush.GetPushes()})
	// The result would fit if the push reports were not counted.
	result.Body = make([]byte, apitransport.MaxMessageSize-proto.Size(withPush)+pushBytes-32)
	request := requestOnce(t, p.r)
	if size := proto.Size(request); size > apitransport.MaxMessageSize {
		t.Fatalf("request is %d bytes, over the %d byte limit", size, apitransport.MaxMessageSize)
	}
	if len(request.GetPushes()) != 1 {
		t.Fatalf("reports = %v, want the push report kept ahead of the result", request.GetPushes())
	}
	for _, report := range request.GetAttempts() {
		if report.GetAttemptId() == lease.GetAttemptId() && report.GetResult() != nil {
			t.Fatal("the result that no longer fits was sent anyway")
		}
	}
}

// serveGit serves the bare repository over HTTP with Basic authentication.
func serveGit(t *testing.T, repo string, authorize func(user, password string) bool) string {
	t.Helper()
	execPath := strings.TrimSpace(fixtureGit(t, t.TempDir(), "--exec-path"))
	handler := &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Dir(repo),
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=runner",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		},
		InheritEnv: []string{"PATH"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if user, password, ok := req.BasicAuth(); !ok || !authorize(user, password) {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/" + filepath.Base(repo)
}

func TestPushHandsTheTokenToGitThroughTheCredentialHelperOnly(t *testing.T) {
	const sentinel = "sentinel-push-token-5f1c"
	const hostPassword = "runner-account-password"
	p := newPushRepo(t, nil)
	var hostRequests atomic.Int32
	url := serveGit(t, p.remote, func(user, password string) bool {
		if user == "runner-account" && password == hostPassword {
			hostRequests.Add(1)
			return true
		}
		return user == "x-access-token" && password == sentinel
	})
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".netrc"), []byte("machine 127.0.0.1 login runner-account password "+hostPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_ALLOW_PROTOCOL", "http:https:file:ssh")
	// Check that the fixture really can authenticate with the host's .netrc.
	if _, err := runGit(t.Context(), "--git-dir", p.r.layout.mirror(), "-c", "credential.helper=", "ls-remote", url); err != nil || hostRequests.Swap(0) == 0 {
		t.Fatalf("the host's .netrc could not authenticate against the test remote: %v", err)
	}
	p.r.cfg.Remote = url
	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}

	// A token the server refuses, as an expired one: nothing is pushed, the
	// runner asks for another token at its sync.
	p.giveToken(t, "expired-token", time.Hour)
	p.pushPending(t)
	if _, pushed := p.remoteRefs(t)[p.ref()]; pushed || !requestOnce(t, p.r).GetPushWanted() || len(requestOnce(t, p.r).GetPushes()) != 0 {
		t.Fatal("a refused push was recorded or the runner kept the refused token")
	}

	p.giveToken(t, sentinel, time.Hour)
	p.pushPending(t)
	if got := p.remoteRefs(t)[p.ref()]; got != one {
		t.Fatalf("attempt ref = %q, want %s pushed with the token the helper supplied", got, one)
	}
	if got := hostRequests.Load(); got != 0 {
		t.Fatalf("the remote saw the host's .netrc credentials on %d requests", got)
	}

	// With production's HTTPS-only policy, the inherited allowlist must not
	// let a local-file push write the next round to the same repository.
	p.r.pushProtocols = []string{"https"}
	p.r.cfg.Remote = p.remote
	if err := p.r.push(p.lease, p.commit(t, "two"), pushPassing); err != nil {
		t.Fatal(err)
	}
	p.pushPending(t)
	if got := p.remoteRefs(t)[p.ref()]; got != one {
		t.Fatalf("disallowed file transport changed the attempt ref to %s", got)
	}

	// The token never reached a file the runner, its mirror or the remote holds.
	for _, root := range []string{p.r.layout.root, p.remote, p.source} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte(sentinel)) {
				t.Errorf("%s contains the push token", path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	config, err := os.ReadFile(filepath.Join(p.r.layout.mirror(), "config"))
	if err != nil || bytes.Contains(config, []byte("credential")) {
		t.Fatalf("mirror configuration = %q (error %v), want no credential settings", config, err)
	}
}

func TestPushTokenWantedBeforeItRunsOut(t *testing.T) {
	p := newPushRepo(t, nil)
	if request := requestOnce(t, p.r); request.GetPushWanted() {
		t.Fatal("asked for a token with nothing to push")
	}
	one := p.commit(t, "one")
	if err := p.r.push(p.lease, one, pushPassing); err != nil {
		t.Fatal(err)
	}
	p.giveToken(t, "token", 9*time.Minute)
	if !requestOnce(t, p.r).GetPushWanted() {
		t.Fatal("did not ask for the next token with 9 minutes left")
	}
	p.giveToken(t, "token", 11*time.Minute)
	if requestOnce(t, p.r).GetPushWanted() {
		t.Fatal("asked for the next token with 11 minutes left")
	}
	p.giveToken(t, "token", 10*time.Second)
	p.pushPending(t)
	if _, pushed := p.remoteRefs(t)[p.ref()]; pushed {
		t.Fatal("pushed with a token that is about to expire")
	}
}
