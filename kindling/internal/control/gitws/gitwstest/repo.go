// Package gitwstest gives tests a Git origin with a workspace cloned from it.
package gitwstest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// IsolateGit gives this process and the Git commands it starts a fixed identity
// and no user or system configuration, as on CI. A package whose tests use a
// Repo calls it from TestMain.
func IsolateGit() error {
	for key, value := range map[string]string{
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME":     "t",
		"GIT_AUTHOR_EMAIL":    "t@t",
		"GIT_COMMITTER_NAME":  "t",
		"GIT_COMMITTER_EMAIL": "t@t",
	} {
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

// Repo is a local stand-in for GitHub: an origin repository, and a kindling
// workspace whose mirror was cloned from it.
type Repo struct {
	t      *testing.T
	Origin string
	State  string // the workspace's state directory
	WS     *gitws.Workspace
	// Token supplies the workspace's credential. A test replaces it before the
	// Git operation it observes.
	Token func(context.Context) (string, error)
}

func NewRepo(t *testing.T) *Repo {
	t.Helper()
	root := t.TempDir()
	r := &Repo{
		t:      t,
		Origin: filepath.Join(root, "origin"),
		State:  filepath.Join(root, "state"),
		Token:  func(context.Context) (string, error) { return "fixture-token", nil },
	}
	r.WS = gitws.New(r.State, "", func(ctx context.Context) (string, error) { return r.Token(ctx) })
	r.WS.SetIdentity(github.Account{Login: "kindling[bot]", ID: 56})
	r.Run("", "init", "-q", "-b", "main", r.Origin)
	r.Commit("main", map[string]string{"a.txt": "one\ntwo\nthree\n", "b.txt": "b\n"}, "base")
	r.Run("", "clone", "-q", "--bare", r.Origin, r.WS.Mirror())
	r.Run(r.WS.Mirror(), "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	return r
}

func (r *Repo) Run(dir string, args ...string) string {
	r.t.Helper()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Commit writes files on branch in origin and returns the new commit.
func (r *Repo) Commit(branch string, files map[string]string, msg string) string {
	r.t.Helper()
	if branch != "main" {
		if r.Run(r.Origin, "branch", "--list", branch) == "" {
			r.Run(r.Origin, "branch", branch, "main")
		}
		r.Run(r.Origin, "checkout", "-q", branch)
	}
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(r.Origin, name)), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.Origin, name), []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	r.Run(r.Origin, "add", "-A")
	r.Run(r.Origin, "commit", "-q", "-m", msg)
	sha := r.Run(r.Origin, "rev-parse", "HEAD")
	if branch != "main" {
		r.Run(r.Origin, "checkout", "-q", "main")
	}
	return sha
}

func (r *Repo) Fetch() { r.Run(r.WS.Mirror(), "fetch", "-q", "origin") }

// CancelAt runs a Git operation and cancels it once marker exists, calling
// atMarker first when it is set. The operation must then fail.
func CancelAt(t *testing.T, marker string, atMarker func(), run func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	reached := false
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			reached = true
			break
		}
	}
	if !reached {
		t.Fatalf("timed out waiting for %s", marker)
	}
	if atMarker != nil {
		atMarker()
	}
	cancel()
	<-done
	if err == nil {
		t.Fatal("cancelled Git operation returned success")
	}
}
