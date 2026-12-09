// Package sandbox runs a command under bubblewrap in an environment taken from
// the commit's own development shell, never from the host.
package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// Env is a development shell's exported variables. ID identifies it: two
// results are comparable only when their commits and IDs match.
type Env struct {
	Vars map[string]string
	ID   string
}

// Variables nix print-dev-env exports that describe the build that produced
// the shell rather than the environment a command should see.
var buildOnlyVars = map[string]bool{
	"HOME": true, "TMPDIR": true, "TEMP": true, "TMP": true, "TEMPDIR": true,
	"NIX_BUILD_TOP": true, "PWD": true, "OLDPWD": true, "SHLVL": true,
	"TERM": true, "SHELL": true, "out": true, "outputs": true,
	"NIX_LOG_FD": true, "builder": true,
}

// LoadEnv evaluates the development shell of the flake in dir. It runs on the
// host: evaluating a flake from an untrusted commit is accepted because Nix
// evaluates it without write access and builds it in its own sandbox
// (docs/design/runner.md, Hermetic environment).
func LoadEnv(ctx context.Context, dir string) (Env, error) {
	// path: because Nix cannot open a Git repository in the SHA-256 format.
	cmd := proc.Command(ctx, "nix", "print-dev-env", "--json", "path:"+dir)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return Env{}, fmt.Errorf("nix print-dev-env: %w: %s", err, tail(stderr.String(), 20))
	}
	return parseEnv(out)
}

func parseEnv(data []byte) (Env, error) {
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
	h := sha256.New()
	for _, name := range sortedKeys(vars) {
		_, _ = fmt.Fprintf(h, "%s=%s\x00", name, vars[name])
	}
	return Env{Vars: vars, ID: hex.EncodeToString(h.Sum(nil))[:16]}, nil
}

const caBundle = "/etc/ssl/certs/ca-certificates.crt"

// Box describes one sandbox. The host is invisible except for /nix/store, the
// worktree and what Mounts names.
type Box struct {
	Env       Env
	Work      string // host worktree, at agent.WorkDir
	WorkWrite bool
	Launch    string // host launch directory, read-only at agent.LaunchDir; optional
	Mounts    []agent.Mount
	Network   bool
	ExtraEnv  []string
}

// Command returns the command that runs argv in the box with agent.WorkDir as
// its working directory. Cancelling ctx kills bubblewrap, and with it every
// process in the box's PID namespace.
func (b Box) Command(ctx context.Context, argv []string) (*exec.Cmd, error) {
	envBin, err := b.Env.lookPath("env")
	if err != nil {
		return nil, err
	}
	shBin, err := b.Env.lookPath("bash")
	if err != nil {
		return nil, err
	}

	args := []string{
		"--unshare-all", "--die-with-parent", "--new-session",
		"--hostname", "kindling",
		"--ro-bind", "/nix/store", "/nix/store",
		"--proc", "/proc", "--dev", "/dev",
		"--tmpfs", "/tmp", "--tmpfs", "/home", "--dir", agent.HomeDir,
		// Scripts name their interpreter by these paths; both resolve into the
		// commit's environment.
		"--symlink", envBin, "/usr/bin/env",
		"--symlink", shBin, "/bin/sh",
		// Trust roots are the one host file every box sees, network or not:
		// some tools, such as lychee even when offline, fail to start without
		// them, and they cannot change a result that needs no network.
		"--ro-bind-try", caBundle, caBundle,
	}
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
			return nil, fmt.Errorf("mount source %q is not absolute", m.Host)
		}
		if m.Write {
			args = append(args, "--bind", m.Host, m.Sandbox)
		} else {
			args = append(args, "--ro-bind", m.Host, m.Sandbox)
		}
	}
	args = append(args, "--chdir", agent.WorkDir, "--")
	args = append(args, argv...)

	cmd := proc.Command(ctx, "bwrap", args...)
	cmd.Env = b.environ()
	return cmd, nil
}

// environ is the box's whole environment: the commit's shell plus fixed values,
// so nothing about the host or the runner's user reaches the command.
func (b Box) environ() []string {
	vars := map[string]string{}
	for k, v := range b.Env.Vars {
		vars[k] = v
	}
	fixed := map[string]string{
		"HOME": agent.HomeDir, "USER": "agent", "LOGNAME": "agent",
		"LANG": "C.UTF-8", "TZ": "UTC", "TMPDIR": "/tmp", "TERM": "dumb",
		"GOTOOLCHAIN": "local", "GOTELEMETRY": "off",
		"SSL_CERT_FILE": caBundle, "NIX_SSL_CERT_FILE": caBundle,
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
	_, err := env.lookPath(name)
	return err == nil
}

func (env Env) lookPath(name string) (string, error) {
	for _, dir := range filepath.SplitList(env.Vars["PATH"]) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 && strings.HasPrefix(p, "/nix/store/") {
			return p, nil
		}
	}
	return "", fmt.Errorf("the dev env provides no %s under /nix/store", name)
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
