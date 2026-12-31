// Package sandbox runs a command under bubblewrap in an environment taken from
// the commit's own development shell, never from the host.
package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// Env is a realised shell's output path, source tree, closure and exports.
type Env struct {
	Vars    map[string]string
	ID      string
	Tree    string
	Closure []string
}

// Deliberate duplication: runner/environment.go (buildOnlyVars and
// parseEnvironment) reads the same print-dev-env output and drops the same
// variables. Join them once kindling launches through runner/sandbox, so one
// realiser serves both.
//
// Variables nix print-dev-env exports that describe the build that produced
// the shell rather than the environment a command should see.
var buildOnlyVars = map[string]bool{
	"HOME":          true,
	"TMPDIR":        true,
	"TEMP":          true,
	"TMP":           true,
	"TEMPDIR":       true,
	"NIX_BUILD_TOP": true,
	"PWD":           true,
	"OLDPWD":        true,
	"SHLVL":         true,
	"TERM":          true,
	"SHELL":         true,
	"out":           true,
	"outputs":       true,
	"NIX_LOG_FD":    true,
	"builder":       true,
}

// LoadEnv evaluates the development shell of the flake in dir. It runs on the
// host: evaluating a flake from an untrusted commit is accepted because Nix
// evaluates it without write access and builds it in its own sandbox
// (docs/design/runner.md, Hermetic environment).
func LoadEnv(ctx context.Context, dir, tree, profile string) (Env, error) {
	// Deliberate duplication: runner/environment.go (Runner.evaluate) also
	// requires a regular lock file. Join them once kindling launches through
	// runner/sandbox.
	lock, err := os.Lstat(filepath.Join(dir, "flake.lock"))
	if err != nil || !lock.Mode().IsRegular() {
		return Env{}, fmt.Errorf("the source tree needs a regular flake.lock")
	}
	system, err := proc.NixSystem(ctx)
	if err != nil {
		return Env{}, err
	}
	// A content hash makes the path reference usable in pure getFlake. The
	// builtin reads the lock without applying nixConfig, even saved approvals.
	hash, err := proc.NixOutput(ctx, "hash", "path", "--sri", dir)
	if err != nil {
		return Env{}, err
	}
	query := url.Values{"lastModified": {"1"}, "narHash": {hash}}
	source := url.URL{Scheme: "path", OmitHost: true, Path: dir, RawQuery: query.Encode()}
	expr := "builtins.getFlake " + strconv.Quote(source.String())
	cmd := proc.NixLocalBuild(ctx, "print-dev-env", "--json", "--profile", profile,
		"--no-update-lock-file", "--no-use-registries", "--option", "accept-flake-config", "false",
		"--option", "pure-eval", "true", "--expr", expr, "devShells."+system+".default")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return Env{}, fmt.Errorf("nix print-dev-env: %w: %s", err, tail(stderr.String(), 20))
	}
	id, err := filepath.EvalSymlinks(profile)
	if err != nil {
		return Env{}, fmt.Errorf("resolve dev shell profile: %w", err)
	}
	closure, err := proc.Closure(ctx, id)
	if err != nil {
		return Env{}, err
	}
	return parseEnv(out, Env{ID: id, Tree: tree, Closure: closure})
}

func parseEnv(data []byte, env Env) (Env, error) {
	var doc struct {
		Variables map[string]struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return Env{}, fmt.Errorf("parse dev env: %w", err)
	}
	vars := map[string]string{}
	for name, v := range doc.Variables {
		if v.Type != "exported" || buildOnlyVars[name] {
			continue
		}
		var s string
		if err := json.Unmarshal(v.Value, &s); err != nil {
			continue
		}
		vars[name] = s
	}
	if vars["PATH"] == "" {
		return Env{}, fmt.Errorf("dev env exports no PATH")
	}
	env.Vars = vars
	for _, name := range []string{"env", "bash"} {
		if _, err := lookPath(env, name); err != nil {
			return Env{}, err
		}
	}
	return env, nil
}

const (
	caBundle    = "/etc/ssl/certs/ca-certificates.crt"
	accountName = "agent"
)

// Box describes one sandbox with a shell, optional harness closure, worktree
// and explicit runtime files.
type Box struct {
	Env       Env
	Harness   []string
	CA        string
	Work      string // host worktree, at agent.WorkDir
	WorkWrite bool
	Launch    string // host launch directory, read-only at agent.LaunchDir; optional
	Mounts    []agent.Mount
	Network   bool
	ExtraEnv  []string
}

// Command returns the command that runs argv in the box with agent.WorkDir as
// its working directory. The caller must call the returned cleanup function
// after running or discarding the command. Cancellation kills the box's process
// group, and with it bubblewrap and every process in the box's PID namespace.
func (b Box) Command(ctx context.Context, argv []string) (*exec.Cmd, func(), error) {
	envBin, err := lookPath(b.Env, "env")
	if err != nil {
		return nil, nil, err
	}
	shBin, err := lookPath(b.Env, "bash")
	if err != nil {
		return nil, nil, err
	}
	if fi, err := os.Stat(b.CA); err != nil || !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("missing pinned CA bundle %q", b.CA)
	}

	args := []string{
		"--unshare-all",
		"--die-with-parent",
		"--new-session",
		"--hostname",
		"kindling",
		"--tmpfs",
		proc.NixStore,
		"--proc",
		"/proc",
		"--dev",
		"/dev",
		"--tmpfs",
		"/tmp",
		"--tmpfs",
		"/home",
		"--dir",
		agent.HomeDir,
		// Scripts name their interpreter by these paths; both resolve into the
		// commit's environment.
		"--symlink",
		envBin,
		"/usr/bin/env",
		"--symlink",
		shBin,
		"/bin/sh",
		"--ro-bind",
		b.CA,
		caBundle,
		"--ro-bind-data",
		"4",
		"/etc/passwd",
		"--ro-bind-data",
		"5",
		"/etc/group",
	}
	// Deliberate duplication: runner/sandbox/sandbox.go also assembles store
	// binds. Share the loop when both launchers can use one sandbox package.
	closure := append(slices.Clone(b.Env.Closure), b.Harness...)
	slices.Sort(closure)
	for _, path := range slices.Compact(closure) {
		if path == "" || proc.StoreRoot(path) != path {
			return nil, nil, fmt.Errorf("invalid sandbox closure member %q", path)
		}
		args = append(args, "--ro-bind", path, path)
	}
	args = append(args, "--remount-ro", proc.NixStore)
	if b.Network {
		args = append(args, "--share-net",
			"--ro-bind-try", "/etc/resolv.conf", "/etc/resolv.conf",
			"--ro-bind-try", "/etc/hosts", "/etc/hosts",
		)
	}
	bind := "--ro-bind"
	if b.WorkWrite {
		bind = "--bind"
	}
	args = append(args, bind, b.Work, agent.WorkDir)
	if b.Launch != "" {
		args = append(args, "--ro-bind", b.Launch, agent.LaunchDir)
	}
	for _, m := range b.Mounts {
		if !filepath.IsAbs(m.Host) {
			return nil, nil, fmt.Errorf("mount source %q is not absolute", m.Host)
		}
		if m.Write {
			args = append(args, "--bind", m.Host, m.Sandbox)
		} else {
			args = append(args, "--ro-bind", m.Host, m.Sandbox)
		}
	}
	args = append(args, "--chdir", agent.WorkDir)
	for _, kv := range b.environ() {
		key, value, _ := strings.Cut(kv, "=")
		if key == "" || strings.ContainsRune(kv, 0) {
			return nil, nil, fmt.Errorf("invalid sandbox environment variable name or value")
		}
		args = append(args, "--setenv", key, value)
	}

	// Deliberate duplication: runner/sandbox/etc.go (WriteEtc) also renders
	// single-entry account files. Share the rendering when both launchers can
	// use one sandbox package.
	uid, gid := os.Getuid(), os.Getgid()
	// Bubblewrap reads setup arguments through a private FD. Its own exec
	// environment and argv carry neither the shell variables nor its secrets.
	data := [...]struct{ name, content string }{
		{"kindling-bwrap", strings.Join(args, "\x00") + "\x00"},
		{"kindling-passwd", fmt.Sprintf("%s:x:%d:%d::%s:/bin/sh\n", accountName, uid, gid, agent.HomeDir)},
		{"kindling-group", fmt.Sprintf("%s:x:%d:\n", accountName, gid)},
	}
	// ExtraFiles assigns these in order to FDs 3, 4 and 5 in the child.
	files := make([]*os.File, 0, len(data))
	closeFiles := func() {
		for _, file := range files {
			_ = file.Close()
		}
	}
	for _, entry := range data {
		file, err := memFile(entry.name, entry.content)
		if err != nil {
			closeFiles()
			return nil, nil, fmt.Errorf("prepare %s: %w", entry.name, err)
		}
		files = append(files, file)
	}
	cmd := proc.Command(ctx, "bwrap", append([]string{"--args", "3", "--"}, argv...)...)
	cmd.Env = []string{}
	cmd.ExtraFiles = files
	return cmd, closeFiles, nil
}

func memFile(name, content string) (*os.File, error) {
	fd, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	_, err = file.WriteString(content)
	if err == nil {
		_, err = file.Seek(0, 0)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// Deliberate duplication: runner/sandbox/sandbox.go assembles the same
// fixed environment. Share it when both launchers use one sandbox package.
//
// environ is the box's whole environment: the commit's shell plus fixed values,
// so nothing about the host or the runner's user reaches the command.
func (b Box) environ() []string {
	vars := map[string]string{}
	for k, v := range b.Env.Vars {
		vars[k] = v
	}
	fixed := map[string]string{
		"HOME":              agent.HomeDir,
		"USER":              accountName,
		"LOGNAME":           accountName,
		"LANG":              "C.UTF-8",
		"TZ":                "UTC",
		"TMPDIR":            "/tmp",
		"TERM":              "dumb",
		"SSL_CERT_FILE":     caBundle,
		"NIX_SSL_CERT_FILE": caBundle,
		// The shell's own value names a build directory on the host, but
		// Nix's compiler wrappers fail without one, so cgo needs it set.
		"NIX_BUILD_TOP": "/tmp",
	}
	for k, v := range fixed {
		vars[k] = v
	}
	for _, kv := range b.ExtraEnv {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	env := make([]string, 0, len(vars))
	for _, k := range sortedKeys(vars) {
		env = append(env, k+"="+vars[k])
	}
	return env
}

// Has reports whether name is provided by the development shell.
func (env Env) Has(name string) bool {
	_, err := lookPath(env, name)
	return err == nil
}

// Deliberate duplication: runner/sandbox/sandbox.go also resolves shell
// tools inside the closure. Share it when both launchers use one sandbox package.
//
// lookPath returns the first executable called name on the shell's PATH that
// proc.CheckExecutable accepts, so it resolves through the environment's closure.
func lookPath(env Env, name string) (string, error) {
	for _, dir := range filepath.SplitList(env.Vars["PATH"]) {
		if proc.StoreRoot(dir) == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if err := proc.CheckExecutable(p, env.Closure); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("the dev env provides no executable %s within its Nix closure", name)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
