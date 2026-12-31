// Package sandbox constructs the command line for a runner unit's sandbox.
package sandbox

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	storeDir = "/nix/store"
	caBundle = "/etc/ssl/certs/ca-certificates.crt"
)

// Env holds the identity, exported variables and Nix store closure of a realised shell.
type Env struct {
	ID      string
	Vars    map[string]string
	Closure []string
}

// Check refuses an environment that exports no PATH or whose closure provides
// no executable env or bash, which the sandbox links as /usr/bin/env and /bin/sh.
func (e Env) Check() error {
	if e.Vars["PATH"] == "" {
		return fmt.Errorf("the dev env exports no PATH")
	}
	for _, name := range []string{"env", "bash"} {
		if _, err := lookPath(e, name); err != nil {
			return err
		}
	}
	return nil
}

// StoreRoot returns the top-level Nix store object that contains path, or ""
// when path is not in the store.
func StoreRoot(path string) string { return storeRoot(path) }

// Tools names absolute paths supplied by the runner's pinned environment.
type Tools struct {
	Bwrap, Pasta, CABundle, Env string
}

type Profile string

const (
	Agent Profile = "agent"
	Fetch Profile = "fetch"
	Check Profile = "check"
)

type permissions struct {
	network, attempt, devices, requireWrite, requireCache bool
}

var profiles = map[Profile]permissions{
	Agent: {network: true, attempt: true},
	Fetch: {network: true, requireWrite: true, requireCache: true},
	Check: {devices: true, requireWrite: true, requireCache: true},
}

// Bind maps a host sign-in directory to its home-relative location in the sandbox.
type Bind struct {
	Host, Sandbox string
}

// Box describes mounts and variables for one unit. Host mount sources are
// runner-owned inputs. A caller must select the work item's paths before making
// the box.
type Box struct {
	Env            Env
	Tools          Tools
	Profile        Profile
	Work           string
	WorkWrite      bool
	Cache          string
	Scratch        string
	Etc            string
	Mirror         string
	Launch         string
	Out            string
	Output         string // operation evidence, writable at the same absolute path
	Services       string
	Requests       string
	RequestClient  string
	RunnerBin      string
	RunnerCommands []string
	WorldRecords   string
	Harness        []string
	SignIns        []Bind
	Devices        []string
	ExtraEnv       []string
	CacheVariable  string
}

// Argv returns the full argv, including the launcher. Runner units do not
// inherit argument file descriptors, and pasta closes inherited descriptors.
func (b Box) Argv(cmd []string) ([]string, error) {
	profile, ok := profiles[b.Profile]
	if !ok {
		return nil, fmt.Errorf("unknown sandbox profile %q", b.Profile)
	}
	if len(cmd) == 0 || cmd[0] == "" {
		return nil, fmt.Errorf("sandbox command is empty")
	}
	if err := b.validate(profile); err != nil {
		return nil, err
	}

	envBin, err := lookPath(b.Env, "env")
	if err != nil {
		return nil, err
	}
	shBin, err := lookPath(b.Env, "bash")
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(b.Tools.CABundle); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("missing pinned CA bundle %q", b.Tools.CABundle)
	}

	var args []string
	if profile.network {
		args = []string{
			b.Tools.Pasta,
			"--config-net",
			"-t",
			"none",
			"-u",
			"none",
			"-T",
			"none",
			"-U",
			"none",
			"--no-map-gw",
			"--map-guest-addr",
			"none",
			"--dns-forward",
			sandboxlayout.DNSForward,
			"-q",
			"--",
		}
	}
	// Inside pasta's user namespace bwrap starts as uid 0. Explicitly drop
	// capabilities so bwrap does not pass its root defaults to the command.
	args = append(args, b.Tools.Bwrap, "--unshare-all", "--cap-drop", "ALL")
	if profile.network {
		args = append(args, "--share-net")
	}
	args = append(args, "--cap-drop", "ALL", "--die-with-parent", "--new-session",
		"--uid", strconv.Itoa(sandboxlayout.UID), "--gid", strconv.Itoa(sandboxlayout.GID), "--hostname", sandboxlayout.Hostname,
		"--tmpfs", storeDir, "--proc", "/proc", "--dev", "/dev", "--dir", sandboxlayout.HomeDir,
		"--symlink", envBin, "/usr/bin/env", "--symlink", shBin, "/bin/sh",
		"--ro-bind", b.Tools.CABundle, caBundle)

	// Deliberate duplication: kindling/internal/sandbox/sandbox.go also assembles
	// store binds. Share the loop when both launchers can use one sandbox package.
	closure := append(slices.Clone(b.Env.Closure), b.Harness...)
	slices.Sort(closure)
	for _, path := range slices.Compact(closure) {
		if path == "" || storeRoot(path) != path {
			return nil, fmt.Errorf("invalid sandbox closure member %q", path)
		}
		// Bubblewrap resolves bind sources, so a top-level symlink could
		// otherwise bind an object outside the closure.
		fi, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("sandbox closure member: %w", err)
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid Nix store object %q", path)
		}
		args = append(args, "--ro-bind", path, path)
	}
	args = append(args, "--remount-ro", storeDir)

	for _, name := range []string{"passwd", "group", "hostname"} {
		args = append(args, "--ro-bind", filepath.Join(b.Etc, name), filepath.Join("/etc", name))
	}
	if profile.network {
		args = append(args, "--ro-bind", filepath.Join(b.Etc, "resolv.conf"), "/etc/resolv.conf",
			"--ro-bind", "/etc/hosts", "/etc/hosts")
	}
	workBind := "--ro-bind"
	if b.WorkWrite {
		workBind = "--bind"
	}
	args = append(args, workBind, b.Work, sandboxlayout.WorkDir, "--bind", b.Scratch, sandboxlayout.TmpDir)
	if b.Cache != "" {
		args = append(args, "--bind", b.Cache, sandboxlayout.CacheDir)
	}
	if b.Mirror != "" {
		args = append(args, "--ro-bind", b.Mirror, b.Mirror)
	}
	if b.Launch != "" {
		args = append(args, "--ro-bind", b.Launch, sandboxlayout.LaunchDir)
	}
	if b.Out != "" {
		args = append(args, "--bind", b.Out, sandboxlayout.OutDir)
	}
	if b.Output != "" {
		args = append(args, "--bind", b.Output, b.Output)
	}
	if b.Services != "" {
		args = append(args, "--bind", b.Services, sandboxlayout.ServicesDir)
	}
	for _, name := range b.RunnerCommands {
		args = append(args, "--ro-bind", b.RunnerBin, filepath.Join(sandboxlayout.RunnerBinDir, name))
	}
	if b.WorldRecords != "" {
		args = append(args, "--ro-bind", b.WorldRecords, sandboxlayout.WorldDir)
	}
	if b.Requests != "" {
		args = append(args, "--ro-bind", b.Requests, sandboxlayout.RequestsDir)
	}
	if b.RequestClient != "" {
		args = append(args, "--ro-bind", b.RequestClient, sandboxlayout.RequestClient)
	}
	for _, signIn := range b.SignIns {
		args = append(args, "--bind", signIn.Host, signIn.Sandbox)
	}
	for _, device := range b.Devices {
		present, err := DevicePresent(device)
		if err != nil {
			return nil, err
		}
		if present {
			args = append(args, "--dev-bind", device, device)
		}
	}
	args = append(args, "--chdir", sandboxlayout.WorkDir, "--clearenv")
	vars, err := commandEnv(b.Env.Vars, sandboxlayout.HomeDir, sandboxlayout.User, caBundle, sandboxlayout.CacheDir, b.CacheVariable, b.ExtraEnv)
	if err != nil {
		return nil, err
	}
	if len(b.RunnerCommands) != 0 || b.RequestClient != "" {
		vars["PATH"] = sandboxlayout.RunnerBinDir + ":" + vars["PATH"]
	}
	for _, key := range slices.Sorted(maps.Keys(vars)) {
		args = append(args, "--setenv", key, vars[key])
	}
	return append(append(args, "--"), cmd...), nil
}

func (b Box) validate(p permissions) error {
	if !p.attempt && (b.Launch != "" || b.Out != "" || b.Services != "" || b.WorldRecords != "" ||
		b.Requests != "" || b.RequestClient != "" || b.RunnerBin != "" ||
		len(b.RunnerCommands)+len(b.Harness)+len(b.SignIns)+len(b.ExtraEnv) != 0) {
		return fmt.Errorf("%s profile does not allow attempt mounts or adapter environment variables", b.Profile)
	}
	if !p.devices && len(b.Devices) != 0 {
		return fmt.Errorf("%s profile does not allow devices", b.Profile)
	}
	if b.Output != "" && b.Profile != Check {
		return fmt.Errorf("%s profile does not allow an operation output mount", b.Profile)
	}
	if p.requireWrite && !b.WorkWrite {
		return fmt.Errorf("%s profile requires writable work", b.Profile)
	}
	if p.requireCache && b.Cache == "" {
		return fmt.Errorf("%s profile requires a cache", b.Profile)
	}
	if b.CacheVariable != "" && b.Cache == "" {
		return fmt.Errorf("cache variable requires a cache mount")
	}
	for _, field := range []struct {
		name, path string
		required   bool
	}{
		{"bwrap", b.Tools.Bwrap, true},
		{"pasta", b.Tools.Pasta, p.network},
		{"CA bundle", b.Tools.CABundle, true},
		{"work", b.Work, true},
		{"scratch", b.Scratch, true},
		{"etc", b.Etc, true},
		{"mirror", b.Mirror, false},
		{"cache", b.Cache, false},
		{"launch", b.Launch, false},
		{"out", b.Out, false},
		{"output", b.Output, false},
		{"services", b.Services, false},
		{"runner executable", b.RunnerBin, len(b.RunnerCommands) != 0},
		{"world records", b.WorldRecords, false},
		{"requests", b.Requests, false},
		{"request client", b.RequestClient, false},
	} {
		if (field.required || field.path != "") && !absolutePath(field.path) {
			return fmt.Errorf("%s path must be clean and absolute: %q", field.name, field.path)
		}
	}
	if b.Mirror != "" {
		for _, reserved := range []string{sandboxlayout.WorkDir, sandboxlayout.WorldDir, sandboxlayout.LaunchDir, sandboxlayout.OutDir, sandboxlayout.RequestsDir, sandboxlayout.CacheDir, sandboxlayout.HomeDir, "/nix", "/etc", "/dev", "/proc", "/usr", "/bin", "/run", "/sys"} {
			if b.Mirror == reserved || within(b.Mirror, reserved) || within(reserved, b.Mirror) {
				return fmt.Errorf("mirror path %q overlaps sandbox path %q", b.Mirror, reserved)
			}
		}
		if b.Mirror == sandboxlayout.TmpDir {
			return fmt.Errorf("mirror path %q would replace scratch", b.Mirror)
		}
	}
	for _, signIn := range b.SignIns {
		if !absolutePath(signIn.Host) || !absolutePath(signIn.Sandbox) || (signIn.Sandbox != sandboxlayout.HomeDir && !within(signIn.Sandbox, sandboxlayout.HomeDir)) {
			return fmt.Errorf("invalid sign-in bind %q to %q", signIn.Host, signIn.Sandbox)
		}
		fi, err := os.Lstat(signIn.Host)
		if err != nil {
			return fmt.Errorf("sign-in directory: %w", err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("sign-in source %q must be a directory", signIn.Host)
		}
	}
	for _, name := range b.RunnerCommands {
		if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name || strings.ContainsRune(name, 0) {
			return fmt.Errorf("invalid runner command name %q", name)
		}
	}
	return nil
}

// DevicePresent accepts an absent device and rejects paths to objects other than
// character devices under /dev. It checks the spelling before resolving links.
func DevicePresent(path string) (bool, error) {
	if err := sandboxlayout.ValidateDevicePath(path); err != nil {
		return false, err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("resolve device %q: %w", path, err)
	}
	fi, err := os.Stat(resolved)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat device %q: %w", path, err)
	}
	if sandboxlayout.ValidateDevicePath(resolved) != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false, fmt.Errorf("device %q must resolve to a character device under /dev", path)
	}
	return true, nil
}

// CredentialBinds maps each adapter-declared credential's parent under sandboxlayout.HomeDir
// to the corresponding directory under hostDir. Binding the parent lets a
// refresh replace the credential atomically and other attempts see the new file.
func CredentialBinds(needs agent.SandboxNeeds, hostDir string) ([]Bind, error) {
	if len(needs.CredentialPaths) == 0 {
		return nil, nil
	}
	if !absolutePath(hostDir) {
		return nil, fmt.Errorf("sign-in root must be clean and absolute: %q", hostDir)
	}
	var binds []Bind
	seen := map[string]bool{}
	for _, path := range needs.CredentialPaths {
		dir := filepath.Dir(path)
		if !absolutePath(path) || !within(path, sandboxlayout.HomeDir) {
			return nil, fmt.Errorf("credential %q must be under %s", path, sandboxlayout.HomeDir)
		}
		if !seen[dir] {
			rel, _ := filepath.Rel(sandboxlayout.HomeDir, dir)
			binds = append(binds, Bind{Host: filepath.Join(hostDir, rel), Sandbox: dir})
			seen[dir] = true
		}
	}
	// A parent mount must precede any more specific mount.
	slices.SortFunc(binds, func(a, b Bind) int { return strings.Compare(a.Sandbox, b.Sandbox) })
	return binds, nil
}

func absolutePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsRune(path, 0)
}

func within(path, dir string) bool {
	return path != dir && (dir == "/" || strings.HasPrefix(path, dir+"/"))
}

// Deliberate duplication: kindling/internal/sandbox/sandbox.go assembles the
// same fixed environment. Share it when both launchers use one sandbox package.
func commandEnv(shell map[string]string, home, user, caBundle, cache, cacheVariable string, extraEnv []string) (map[string]string, error) {
	if err := sandboxlayout.ValidateCacheVariable(cacheVariable); err != nil {
		return nil, err
	}
	vars := map[string]string{}
	maps.Copy(vars, shell)
	maps.Copy(vars, sandboxlayout.FixedEnvironment(home, user, caBundle))
	if cacheVariable != "" {
		vars[cacheVariable] = cache
	}
	for _, kv := range extraEnv {
		key, value, found := strings.Cut(kv, "=")
		if !found {
			return nil, fmt.Errorf("adapter environment entry requires a name and a value")
		}
		vars[key] = value
	}
	for key, value := range vars {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("invalid command environment variable name or value")
		}
	}
	return vars, nil
}

// Deliberate duplication: kindling/internal/sandbox/sandbox.go and
// kindling/internal/proc/nix.go perform the same closure checks. Share them
// when both launchers use one sandbox package.
func lookPath(env Env, name string) (string, error) {
	for _, dir := range filepath.SplitList(env.Vars["PATH"]) {
		if storeRoot(dir) == "" {
			continue
		}
		path := filepath.Join(dir, name)
		if !slices.Contains(env.Closure, storeRoot(path)) {
			continue
		}
		target, err := filepath.EvalSymlinks(path)
		if err != nil || !slices.Contains(env.Closure, storeRoot(target)) {
			continue
		}
		fi, err := os.Stat(target)
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return path, nil
		}
	}
	return "", fmt.Errorf("the dev env provides no executable %s within its Nix closure", name)
}

// HasExecutable reports whether a command is executable within the shell's
// closure. It reads the shell's PATH and does not run the command.
func (e Env) HasExecutable(name string) bool {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." {
		return false
	}
	_, err := lookPath(e, name)
	return err == nil
}

func storeRoot(path string) string {
	rel, ok := strings.CutPrefix(path, storeDir+"/")
	if !ok || !absolutePath(path) {
		return ""
	}
	name, _, _ := strings.Cut(rel, "/")
	return storeDir + "/" + name
}
