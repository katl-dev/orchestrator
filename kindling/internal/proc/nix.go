package proc

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const NixStore = "/nix/store"

// NixLocalBuild keeps shell builds and the startup probe on the same store's
// local builder. The daemon accepts an empty builders setting from any client.
func NixLocalBuild(ctx context.Context, args ...string) *exec.Cmd {
	return Command(ctx, "nix", append(args, "--builders", "", "--option", "sandbox-fallback", "false")...)
}

func RequireNixSandbox(ctx context.Context, shell string) error {
	system, err := NixSystem(ctx)
	if err != nil {
		return err
	}
	// A strict builder rejects this derivation before trying its deliberately
	// nonexistent executable. Other failures do not establish the policy.
	expr := `builtins.derivation {
	  name = "kindling-sandbox-policy-probe";
	  system = ` + strconv.Quote(system) + `;
	  builder = "/kindling-sandbox-policy-probe";
	  __noChroot = true;
	}`
	cmd := NixLocalBuild(ctx, "build", "--no-link", "--option", "substitute", "false", "--expr", expr)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil || !strings.Contains(string(out), "has '__noChroot' set, but that's not allowed when 'sandbox' is 'true'") {
		return fmt.Errorf("the Nix build store must enforce sandbox = true (probe exit: %v): %s", err, strings.TrimSpace(string(out)))
	}

	// A new ordinary build verifies that strict policy can actually create
	// the private PID namespace. Some daemons allow falling back at runtime.
	root := StoreRoot(shell)
	if root == "" {
		return fmt.Errorf("missing packaged shell for the Nix sandbox probe")
	}
	expr = `builtins.derivation {
	  name = "kindling-sandbox-runtime-probe";
	  system = ` + strconv.Quote(system) + `;
	  builder = builtins.appendContext ` + strconv.Quote(shell) + ` {
	    ` + strconv.Quote(root) + ` = { path = true; };
	  };
	  args = [ "-ec" ''test "$$" -eq 1 && : > "$out"'' ];
	  nonce = ` + strconv.Quote(rand.Text()) + `;
	}`
	cmd = NixLocalBuild(ctx, "build", "--no-link", "--option", "substitute", "false", "--expr", expr)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("verify the Nix build sandbox: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func NixSystem(ctx context.Context) (string, error) {
	return NixOutput(ctx, "config", "show", "system")
}

func NixOutput(ctx context.Context, args ...string) (string, error) {
	var stderr strings.Builder
	cmd := Command(ctx, "nix", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("nix %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// Deliberate duplication: runner/sandbox/sandbox.go also finds store roots.
// Share the check when both launchers use one sandbox package.
//
// StoreRoot returns the top-level store object containing path.
func StoreRoot(path string) string {
	rel, ok := strings.CutPrefix(path, NixStore+"/")
	if !ok || filepath.Clean(path) != path {
		return ""
	}
	name, _, _ := strings.Cut(rel, "/")
	if name == "" {
		return ""
	}
	return NixStore + "/" + name
}

// Deliberate duplication: runner/environment.go (Runner.closure) runs the same
// path-info query and checks. Join them once kindling launches through
// runner/sandbox.
//
// Closure returns the sorted closure of roots, each a top-level store object.
func Closure(ctx context.Context, roots ...string) ([]string, error) {
	for _, root := range roots {
		if root == "" || StoreRoot(root) != root {
			return nil, fmt.Errorf("invalid Nix store root %q", root)
		}
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("no Nix store roots")
	}
	out, err := NixOutput(ctx, append([]string{"path-info", "--recursive"}, roots...)...)
	if err != nil {
		return nil, err
	}
	closure := strings.Fields(out)
	slices.Sort(closure)
	closure = slices.Compact(closure)
	for _, path := range closure {
		if StoreRoot(path) != path {
			return nil, fmt.Errorf("invalid Nix closure member %q", path)
		}
		// A top-level symlink would have its host target bound by bwrap.
		// Store objects mounted here must be directories or regular files.
		fi, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid Nix store object %s", path)
		}
	}
	for _, root := range roots {
		if !slices.Contains(closure, root) {
			return nil, fmt.Errorf("root %s is missing from the Nix closure", root)
		}
	}
	return closure, nil
}

// Deliberate duplication: runner/sandbox/sandbox.go also checks executables
// against the mounted closure. Share it when both launchers use one sandbox package.
//
// CheckExecutable requires the supplied path and its resolved target to be
// executable through the closure that will be mounted in the box.
func CheckExecutable(path string, closure []string) error {
	if !slices.Contains(closure, StoreRoot(path)) {
		return fmt.Errorf("%q is outside its Nix closure", path)
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if !slices.Contains(closure, StoreRoot(target)) {
		return fmt.Errorf("%s resolves outside its Nix closure to %s", path, target)
	}
	fi, err := os.Stat(target)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not executable", path)
	}
	return nil
}
