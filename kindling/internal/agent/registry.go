package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// Set by the Kindling package. The binary's reference also roots the manifest
// and every package named in it.
var runtimeManifest string

type Runtime struct {
	CA         string             `json:"ca"`
	ProbeShell string             `json:"probeShell"`
	Tools      []string           `json:"tools"`
	Harnesses  map[string]Package `json:"harnesses"`
}

type Package struct {
	Root       string `json:"root"`
	Executable string `json:"executable"`
}

func ReadRuntime() (Runtime, error) {
	if runtimeManifest == "" {
		return Runtime{}, fmt.Errorf("this binary has no runtime manifest; install the Kindling Nix package")
	}
	data, err := os.ReadFile(runtimeManifest)
	if err != nil {
		return Runtime{}, err
	}
	var runtime Runtime
	err = json.Unmarshal(data, &runtime)
	return runtime, err
}

// Known returns the capabilities of every harness kindling has an adapter for,
// keyed by the name profiles use.
func Known() map[string]Capabilities {
	return map[string]Capabilities{
		"claude": (&Claude{}).Capabilities(),
		"codex":  (&Codex{}).Capabilities(),
	}
}

type installed struct {
	versioned
	executable string
	version    string
	closure    []string
}

func (h *installed) Prepare(spec Spec) (Launch, error) {
	launch, err := h.versioned.Prepare(spec)
	launch.Executable, launch.Version = h.executable, h.version
	launch.Needs.Closure = h.closure
	return launch, err
}

type versioned interface {
	Harness
	versionCommand() []string
	parseVersion(string) string
}

// New verifies the installed package with the isolated probe before using its
// adapter. The executable remains at its declared path, including when a Nix
// package exposes it through a wrapper or a symlink.
func New(ctx context.Context, name string, pkg Package, version, auth, stateDir string,
	probe func(context.Context, []string, []string) (string, error),
) (*installed, error) {
	if pkg.Root == "" || proc.StoreRoot(pkg.Executable) != pkg.Root {
		return nil, fmt.Errorf("%s: missing or invalid harness package in the Kindling runtime", name)
	}
	closure, err := proc.Closure(ctx, pkg.Root)
	if err != nil {
		return nil, err
	}
	if err := proc.CheckExecutable(pkg.Executable, closure); err != nil {
		return nil, err
	}
	h, err := adapter(name, pkg.Executable, auth, stateDir)
	if err != nil {
		return nil, err
	}
	output, err := probe(ctx, h.versionCommand(), closure)
	if err != nil {
		return nil, fmt.Errorf("%s version probe: %w", name, err)
	}
	actual := h.parseVersion(output)
	if actual == "" || version != "" && actual != version {
		return nil, fmt.Errorf("%s version probe returned %q, want version %q", name, output, version)
	}
	return &installed{versioned: h, executable: pkg.Executable, version: actual, closure: closure}, nil
}

func adapter(name, bin, auth, stateDir string) (versioned, error) {
	if _, err := os.Stat(auth); err != nil {
		return nil, fmt.Errorf("%s sign-in: %w", name, err)
	}
	switch name {
	case "claude":
		// The placeholder is reused across starts as the mount point for auth.
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(filepath.Join(stateDir, ".credentials.json"), os.O_CREATE|os.O_RDONLY, 0o600)
		if err != nil {
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		return &Claude{Bin: bin, ConfigDir: stateDir, Credentials: auth}, nil
	case "codex":
		// auth is CODEX_HOME, which holds the sign-in and the sessions.
		if _, err := os.Stat(filepath.Join(auth, "auth.json")); err != nil {
			return nil, fmt.Errorf("codex sign-in: %w", err)
		}
		return &Codex{Bin: bin, Home: auth}, nil
	}
	return nil, fmt.Errorf("no adapter for harness %q", name)
}
