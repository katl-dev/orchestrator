package steering_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/controlplane/steering"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/internal/cli"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	maintainer = "maintainer-token"
	runner     = "runner-token"
	trustedID  = 11
)

type fixture struct {
	store *controlplane.Store
	fake  *githubtest.Server
	cache *github.Cache
	ops   *steering.Steering
}

func setup(t *testing.T) fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	fake, client := githubtest.New(t)
	cache := github.NewCache(client, nil, nil)
	return fixture{store, fake, cache, steering.New(client, cache, admission.New(cache, client, nil, []int64{trustedID}))}
}

func (f fixture) connect(t *testing.T, options ...apiserver.Option) *grpc.ClientConn {
	t.Helper()
	server, err := apiserver.NewServer(maintainer, map[string]string{"worker": runner},
		func() (*controlplane.Store, error) { return f.store, nil }, nil, options...)
	if err != nil {
		t.Fatal(err)
	}
	return apitest.Connect(t, server)
}

func (f fixture) connectSteering(t *testing.T) *grpc.ClientConn {
	t.Helper()
	return f.connect(t, apiserver.WithSteering(func() *steering.Steering { return f.ops }))
}

func (f fixture) scopeIssue() {
	f.fake.Mu.Lock()
	defer f.fake.Mu.Unlock()
	f.fake.Issues = []githubtest.TestIssue{testIssue(7, 1)}
	f.fake.Milestones = []githubtest.TestMilestone{
		{Number: 1, Title: "Original"},
		{Number: 2, Title: "Next release"},
		{Number: 3, Title: "Closed release", Closed: true},
	}
}

func testIssue(number, milestone int) githubtest.TestIssue {
	return githubtest.TestIssue{PostedIssue: githubtest.PostedIssue{Number: number, Milestone: milestone}, State: "OPEN"}
}

func (f fixture) releaseIssue(t *testing.T, number int64) {
	t.Helper()
	const key = "next"
	data, err := json.Marshal(release.Record{Key: key, Issue: github.KeyedCreate{ObjectID: number}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: key}, controlplane.Change{
		Phase: string(release.Opening),
		Data:  data,
		Cause: "release checkpointed",
	}); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) controlIssue(t *testing.T, number int64) {
	t.Helper()
	record := control.Record{Issue: github.KeyedCreate{ObjectID: number}}
	if err := record.Save(t.Context(), f.store, "open", "control issue checkpointed"); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) writes(t *testing.T, want ...string) {
	t.Helper()
	f.fake.Mu.Lock()
	defer f.fake.Mu.Unlock()
	if !slices.Equal(f.fake.Writes, want) {
		t.Fatalf("GitHub writes = %v, want %v", f.fake.Writes, want)
	}
}

func run(t *testing.T, conn *grpc.ClientConn, token string, code int, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	if got := cli.New(conn, token, &out, &stderr).Run(t.Context(), args); got != code {
		t.Fatalf("seter %q exited %d, want %d (stdout %q, stderr %q)", args, got, code, &out, &stderr)
	}
	if code == 0 {
		return out.String()
	}
	if out.Len() != 0 {
		t.Errorf("seter %q printed %q on failure", args, &out)
	}
	return stderr.String()
}

func contains(t *testing.T, output string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(output, part) {
			t.Errorf("output %q lacks %q", output, part)
		}
	}
}

func (f fixture) cachedMilestone(t *testing.T, want int) {
	t.Helper()
	got, err := f.cache.Issue(t.Context(), 7)
	if err != nil || got.Milestone.Number != want {
		t.Fatalf("cached milestone = %d, %v, want %d", got.Milestone.Number, err, want)
	}
}

func TestScope(t *testing.T) {
	t.Run("sets and repeats", func(t *testing.T) {
		f := setup(t)
		f.scopeIssue()
		conn := f.connectSteering(t)
		// An unconditional PATCH would leave two writes.
		for range 2 {
			contains(t, run(t, conn, maintainer, 0, "scope", "7", "Next release"), "Next release", issues.URL("o/r", 7))
		}
		f.writes(t, "milestone-7-to-2")
	})
	t.Run("uses the live issue", func(t *testing.T) {
		f := setup(t)
		f.scopeIssue()
		f.cachedMilestone(t, 1)
		f.fake.Mu.Lock()
		f.fake.Issues[0].Milestone = 2
		f.fake.Mu.Unlock()
		// A decision from the cached milestone would write again.
		run(t, f.connectSteering(t), maintainer, 0, "scope", "7", "Next release")
		f.writes(t)
	})
	t.Run("lost write response", func(t *testing.T) {
		f := setup(t)
		f.scopeIssue()
		f.cachedMilestone(t, 1)
		f.fake.Mu.Lock()
		f.fake.LosePatchResponse = 7
		f.fake.Mu.Unlock()
		conn := f.connectSteering(t)
		contains(t, run(t, conn, maintainer, 1, "scope", "7", "Next release"), "Unavailable", "safe to run the command again")
		// Invalidating only on success would leave the old cached milestone.
		f.cachedMilestone(t, 2)
		run(t, conn, maintainer, 0, "scope", "7", "Next release")
		f.writes(t, "milestone-7-to-2")
	})
	t.Run("requires an exact open title", func(t *testing.T) {
		f := setup(t)
		f.scopeIssue()
		conn := f.connectSteering(t)
		// Listing all milestones or creating an absent title would write.
		for _, title := range []string{"Unknown", "Closed release", "next release"} {
			contains(t, run(t, conn, maintainer, 1, "scope", "7", title), "NotFound", title)
		}
		f.writes(t)
	})
}

func TestPauseTargets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		number int
	}{
		{"new work", []string{"pause"}, 17},
		{"release", []string{"pause", "release"}, 18},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.controlIssue(t, 17)
			f.releaseIssue(t, 18)
			f.fake.Mu.Lock()
			f.fake.Issues = []githubtest.TestIssue{testIssue(17, 0), testIssue(18, 0)}
			f.fake.Mu.Unlock()
			conn := f.connectSteering(t)
			// Both issues exist so a swapped target could succeed but write elsewhere.
			for range 2 {
				contains(t, run(t, conn, maintainer, 0, tc.args...), issues.URL("o/r", tc.number), issues.ActionNeededLabel, "resume")
			}
			f.writes(t, fmt.Sprintf("label-%d", tc.number))
			f.fake.Mu.Lock()
			defer f.fake.Mu.Unlock()
			if got := f.fake.Labels[tc.number]; got != issues.ActionNeededLabel {
				t.Errorf("issue #%d label = %q, want %q", tc.number, got, issues.ActionNeededLabel)
			}
		})
	}
}

func TestPauseAttribution(t *testing.T) {
	for _, tc := range []struct {
		name  string
		actor int
		code  int
		want  []string
	}{
		// Only accepting the App would reject a configured maintainer.
		{"trusted", trustedID, 0, []string{"Paused", issues.URL("o/r", 17)}},
		// Trusting EnsureLabel's success alone would accept this other account.
		{"untrusted", 99, 1, []string{"FailedPrecondition", "pause is not in effect", "Remove " + issues.ActionNeededLabel, issues.URL("o/r", 17)}},
		// Treating delayed attribution as untrusted would ask for a removal.
		{"unconfirmed", 0, 1, []string{"Unavailable", "pause is unconfirmed", "Run the command again"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.controlIssue(t, 17)
			f.fake.Mu.Lock()
			f.fake.Issues = []githubtest.TestIssue{testIssue(17, 0)}
			f.fake.Labels[17] = issues.ActionNeededLabel
			f.fake.LabelActors[17] = tc.actor
			f.fake.Mu.Unlock()
			contains(t, run(t, f.connectSteering(t), maintainer, tc.code, "pause"), tc.want...)
			f.writes(t)
			f.fake.Mu.Lock()
			defer f.fake.Mu.Unlock()
			// An unconditional AddLabel would replace the actor with the App.
			if got := f.fake.LabelActors[17]; got != tc.actor {
				t.Errorf("label actor = %d, want %d", got, tc.actor)
			}
		})
	}
}

func TestPauseRequiresCheckpoint(t *testing.T) {
	f := setup(t)
	conn := f.connectSteering(t)
	// These cases reject guessing a target or writing to issue zero.
	contains(t, run(t, conn, maintainer, 1, "pause"), "FailedPrecondition", "no control issue")
	contains(t, run(t, conn, maintainer, 1, "pause", "release"), "FailedPrecondition", "no release in work")
	f.releaseIssue(t, 0)
	contains(t, run(t, conn, maintainer, 1, "pause", "release"), "FailedPrecondition", "release in work has no issue")
	f.writes(t)
}

func TestSteeringAuthorizationAndReadiness(t *testing.T) {
	f := setup(t)
	// An unset option and a loader whose dependency is pending both stop
	// before reading the control issue. A runner is denied before either check.
	for _, conn := range []*grpc.ClientConn{
		f.connect(t),
		f.connect(t, apiserver.WithSteering(func() *steering.Steering { return nil })),
	} {
		for _, args := range [][]string{{"scope", "7", "Next release"}, {"pause"}} {
			contains(t, run(t, conn, maintainer, 1, args...), "Unavailable")
		}
		api := apiv1.NewAPIClient(conn)
		auth := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+maintainer)
		// Validation must run even while GitHub steering is unavailable.
		if _, err := api.Pause(auth, &apiv1.PauseRequest{}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("unspecified Pause target: %v, want InvalidArgument", err)
		}
		if _, err := api.SetScope(auth, &apiv1.SetScopeRequest{}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("empty SetScope request: %v, want InvalidArgument", err)
		}
	}
	conn := f.connectSteering(t)
	// Ready endpoints must still reject a runner token.
	for _, args := range [][]string{{"scope", "7", "Next release"}, {"pause"}} {
		contains(t, run(t, conn, runner, 1, args...), "PermissionDenied")
	}
	f.writes(t)
}
