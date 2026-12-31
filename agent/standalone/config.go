package standalone

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/codex"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

type adapter struct {
	name, variable, fallback string
	newHarness               func(string, string) agent.Harness
}

var adapters = []adapter{
	{"claude", "CLAUDE_CONFIG_DIR", ".claude", func(bin, dir string) agent.Harness { return claude.New(bin, dir) }},
	{"codex", "CODEX_HOME", ".codex", func(bin, dir string) agent.Harness { return codex.New(bin, dir) }},
}

// Harnesses discovers local executables and their configuration directories.
func Harnesses(getenv func(string) string) (map[string]agent.Harness, error) {
	return discover(func(h adapter) (string, error) {
		dir := getenv(h.variable)
		if dir == "" {
			var err error
			if dir, err = homePath(getenv, h.fallback); err != nil {
				return "", err
			}
		}
		return filepath.Abs(dir)
	}, false)
}

// SandboxHarnesses discovers local executables like Harnesses, but gives each
// adapter the sign-in directory the sandbox shows it under its home. The
// host's configuration variables do not apply there.
func SandboxHarnesses(func(string) string) (map[string]agent.Harness, error) {
	return discover(func(h adapter) (string, error) {
		return filepath.Join(sandboxlayout.HomeDir, h.fallback), nil
	}, true)
}

// discover builds each adapter found on PATH. A sandbox mounts a Nix store
// object and not the profile symlink that names it, so resolveLinks makes the
// executable the store path the sandbox can run.
func discover(configDir func(adapter) (string, error), resolveLinks bool) (map[string]agent.Harness, error) {
	harnesses := make(map[string]agent.Harness)
	for _, h := range adapters {
		bin, err := exec.LookPath(h.name)
		if err != nil {
			continue
		}
		bin, err = filepath.Abs(bin)
		if err == nil && resolveLinks {
			bin, err = filepath.EvalSymlinks(bin)
		}
		if err != nil {
			return nil, err
		}
		dir, err := configDir(h)
		if err != nil {
			return nil, err
		}
		harnesses[h.name] = h.newHarness(bin, dir)
	}
	return harnesses, nil
}

// KnownCapabilities describes all adapters for config validation. Their
// Capabilities methods are independent of the executable and configuration paths.
func KnownCapabilities() map[string]agent.Capabilities {
	capabilities := make(map[string]agent.Capabilities, len(adapters))
	for _, h := range adapters {
		capabilities[h.name] = h.newHarness("", "").Capabilities()
	}
	return capabilities
}

// Options names the local inputs and optional overrides for one attempt.
type Options struct {
	Profile, Role, BriefFile, Dir, ConfigFile string
	Spend                                     *float64
	Runtime                                   *time.Duration
}

// Load resolves the input files, profile, and role defaults.
func Load(o Options, getenv func(string) string) (Attempt, error) {
	profile, err := agent.ParseProfile(o.Profile)
	if err != nil {
		return Attempt{}, err
	}
	tmpl, err := roles.Load(o.Role)
	if err != nil {
		return Attempt{}, err
	}
	spend, runtime := tmpl.Limits.AttemptSpend, tmpl.Limits.TurnRuntime
	if o.Spend != nil {
		spend = *o.Spend
	}
	if o.Runtime != nil {
		runtime = *o.Runtime
	}
	// Deliberate duplication: roles/format.go (Limits.Override) checks the same
	// spend and runtime constraints on TOML inputs. Load receives typed options.
	// Share validation if another caller needs typed limit overrides.
	if spend < 0 || math.IsNaN(spend) || math.IsInf(spend, 0) || runtime < 0 {
		return Attempt{}, errors.New("spend and runtime must be finite and nonnegative")
	}

	harnesses, err := Harnesses(getenv)
	if err != nil {
		return Attempt{}, err
	}
	harness := harnesses[profile.Harness]
	if harness == nil {
		return Attempt{}, fmt.Errorf("harness %q is unavailable on PATH", profile.Harness)
	}
	capabilities := KnownCapabilities()
	config, err := agent.LoadConfig(o.ConfigFile, capabilities)
	if err != nil {
		return Attempt{}, err
	}
	model := config.Models[profile.ModelAlias()]
	if strings.TrimSpace(model) == "" {
		return Attempt{}, fmt.Errorf("model alias %q has no ID", profile.ModelAlias())
	}
	if _, ok := config.Prices[model]; !ok {
		return Attempt{}, fmt.Errorf("model %q has no price", model)
	}
	if !slices.Contains(capabilities[profile.Harness].Efforts, profile.Effort) {
		return Attempt{}, fmt.Errorf("profile %q has unsupported effort %q", profile, profile.Effort)
	}
	brief, err := os.ReadFile(o.BriefFile)
	if err != nil {
		return Attempt{}, err
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return Attempt{}, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return Attempt{}, err
	}
	if !info.IsDir() {
		return Attempt{}, fmt.Errorf("%q is not a directory", dir)
	}

	state := getenv("XDG_STATE_HOME")
	if state == "" {
		state, err = homePath(getenv, ".local", "state")
		if err != nil {
			return Attempt{}, err
		}
	}
	launchDir, err := filepath.Abs(filepath.Join(state, "seter", "launch", profile.Harness, tmpl.Role))
	if err != nil {
		return Attempt{}, err
	}
	return Attempt{
		Harness:   harness,
		Profile:   profile,
		ModelID:   model,
		Template:  tmpl,
		Brief:     string(brief),
		Dir:       dir,
		LaunchDir: launchDir,
		Prices:    config.Prices,
		Spend:     spend,
		Runtime:   runtime,
	}, nil
}

func homePath(getenv func(string) string, parts ...string) (string, error) {
	home := getenv("HOME")
	if home == "" {
		return "", errors.New("HOME is required to resolve the default directory")
	}
	return filepath.Join(append([]string{home}, parts...)...), nil
}
