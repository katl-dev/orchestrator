// Package target parses the configuration supplied by a target repository.
package target

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/katl-dev/orchestrator/issues"
)

// Config is the validated contents of .seter/target.toml.
type Config struct {
	Environment Environment         `toml:"environment"`
	Commands    Commands            `toml:"commands"`
	Check       Check               `toml:"check"`
	Gates       map[string]Gate     `toml:"gates"`
	Journeys    Journeys            `toml:"journeys"`
	Agents      Agents              `toml:"agents"`
	Risk        Risk                `toml:"risk"`
	Paths       map[string][]string `toml:"paths"`
	Intake      Intake              `toml:"intake"`
	Scope       Scope               `toml:"scope"`
	Queue       struct{}            `toml:"queue"`
}

type Environment struct {
	Shell         string   `toml:"shell"`
	Systems       []string `toml:"systems"`
	CacheVariable string   `toml:"cache_variable"`
	Paths         []string `toml:"paths"`
}

type Commands struct {
	Prepare []string   `toml:"prepare"`
	Refresh []string   `toml:"refresh"`
	Fix     [][]string `toml:"fix"`
	Context []string   `toml:"context"`
	Focused []string   `toml:"focused"`
	Check   []string   `toml:"check"`
	Timeout duration   `toml:"timeout"`
}

type Check struct {
	Flakes string `toml:"flakes"`
}

type Gate struct {
	Command  []string `toml:"command"`
	Paths    []string `toml:"paths"`
	Requires []string `toml:"requires"`
	Timeout  duration `toml:"timeout"`
}

type Journeys struct {
	Build    []string `toml:"build"`
	Up       []string `toml:"up"`
	Clean    []string `toml:"clean"`
	Requires []string `toml:"requires"`
	Timeout  duration `toml:"timeout"`
	// PassedLabel is the label added to a pull request whose journey passed.
	// Empty means unset; an explicit empty value is refused in Parse.
	PassedLabel string `toml:"passed_label"`
}

type Agents struct {
	Guidance string `toml:"guidance"`
}

type Risk struct {
	Paths []string `toml:"paths"`
	Label string   `toml:"label"`
}

type Intake struct {
	issues.Config
	AreaPrefix     string `toml:"area_prefix"`
	PriorityPrefix string `toml:"priority_prefix"`
}

// Scope names the work seter does within the target.
type Scope struct {
	// Milestone is the title of the milestone seter works. Empty means none is
	// named, and every selected issue is admissible.
	Milestone string `toml:"milestone"`
}

type duration struct{ time.Duration }

func (d *duration) UnmarshalTOML(value any) error {
	raw, ok := value.(string)
	if !ok {
		return fmt.Errorf("timeout must be a duration string")
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return err
	}
	if parsed <= 0 {
		return fmt.Errorf("timeout must be positive")
	}
	d.Duration = parsed
	return nil
}

// Parse decodes and validates the entire target file.
func Parse(data []byte) (Config, error) {
	var cfg Config
	metadata, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return Config{}, err
	}
	if keys := metadata.Undecoded(); len(keys) != 0 {
		return Config{}, fmt.Errorf("unknown target configuration key %s", keys[0])
	}
	// A present, empty title is a mistake, not the absence of a milestone, so
	// the decoded value alone cannot tell the two apart. The decoder matches
	// keys without regard to case, so presence does too, and spellings that
	// differ only in case would write the same field in an arbitrary order.
	switch spellings := scopeMilestoneKeys(metadata); {
	case spellings > 1:
		return Config{}, fmt.Errorf("scope.milestone is set more than once")
	case spellings == 1 && cfg.Scope.Milestone == "":
		return Config{}, fmt.Errorf("scope.milestone must be a milestone title")
	}
	if cfg.Journeys.PassedLabel == "" && definesPassedLabel(metadata) {
		return Config{}, fmt.Errorf("journeys.passed_label must be a non-empty label")
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// scopeMilestoneKeys counts the keys the decoder resolves to scope.milestone.
func scopeMilestoneKeys(metadata toml.MetaData) int {
	n := 0
	for _, key := range metadata.Keys() {
		if len(key) == 2 && strings.EqualFold(key[0], "scope") && strings.EqualFold(key[1], "milestone") {
			n++
		}
	}
	return n
}

// definesPassedLabel reports whether the file sets journeys.passed_label under
// any spelling the decoder assigns to the field: it matches keys without regard
// to case, which IsDefined does not.
func definesPassedLabel(metadata toml.MetaData) bool {
	for _, key := range metadata.Keys() {
		if len(key) == 2 && strings.EqualFold(key[0], "journeys") && strings.EqualFold(key[1], "passed_label") {
			return true
		}
	}
	return false
}

func (cfg Config) validate() error {
	if err := validateCommand("commands.check", cfg.Commands.Check); err != nil {
		return err
	}
	if cfg.Commands.Timeout.Duration == 0 {
		return fmt.Errorf("commands.timeout is required")
	}
	for i, args := range cfg.Commands.Fix {
		if err := validateCommand(fmt.Sprintf("commands.fix[%d]", i), args); err != nil {
			return err
		}
	}
	for _, command := range []struct {
		name string
		args []string
	}{
		{"commands.prepare", cfg.Commands.Prepare},
		{"commands.refresh", cfg.Commands.Refresh},
		{"commands.context", cfg.Commands.Context},
		{"commands.focused", cfg.Commands.Focused},
		{"journeys.build", cfg.Journeys.Build},
		{"journeys.up", cfg.Journeys.Up},
		{"journeys.clean", cfg.Journeys.Clean},
	} {
		if command.args != nil {
			if err := validateCommand(command.name, command.args); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		gate := cfg.Gates[name]
		key := "gates." + name
		if err := validateCommand(key+".command", gate.Command); err != nil {
			return err
		}
		if gate.Timeout.Duration == 0 {
			return fmt.Errorf("%s.timeout is required", key)
		}
		if err := validateGlobs(key+".paths", gate.Paths); err != nil {
			return err
		}
	}
	if err := validateGlobs("risk.paths", cfg.Risk.Paths); err != nil {
		return err
	}
	for _, class := range slices.Sorted(maps.Keys(cfg.Paths)) {
		if err := validateGlobs("paths."+class, cfg.Paths[class]); err != nil {
			return err
		}
	}
	return nil
}

func validateCommand(key string, args []string) error {
	if len(args) == 0 || args[0] == "" {
		return fmt.Errorf("%s must be an argument list with a non-empty program", key)
	}
	return nil
}

func validateGlobs(key string, globs []string) error {
	for _, glob := range globs {
		for segment := range strings.SplitSeq(glob, "/") {
			if segment == "**" {
				continue
			}
			// On a mismatch against the empty name, Match still checks the
			// remaining pattern for syntax errors.
			if _, err := path.Match(segment, ""); err != nil {
				return fmt.Errorf("%s glob %q: %w", key, glob, err)
			}
		}
	}
	return nil
}

// Clone returns a snapshot whose slices and maps can be changed independently.
func (cfg Config) Clone() Config {
	cfg.Environment.Systems = slices.Clone(cfg.Environment.Systems)
	cfg.Environment.Paths = slices.Clone(cfg.Environment.Paths)
	cfg.Commands.Prepare = slices.Clone(cfg.Commands.Prepare)
	cfg.Commands.Refresh = slices.Clone(cfg.Commands.Refresh)
	cfg.Commands.Fix = slices.Clone(cfg.Commands.Fix)
	for i, args := range cfg.Commands.Fix {
		cfg.Commands.Fix[i] = slices.Clone(args)
	}
	cfg.Commands.Context = slices.Clone(cfg.Commands.Context)
	cfg.Commands.Focused = slices.Clone(cfg.Commands.Focused)
	cfg.Commands.Check = slices.Clone(cfg.Commands.Check)
	cfg.Gates = maps.Clone(cfg.Gates)
	for name, gate := range cfg.Gates {
		gate.Command = slices.Clone(gate.Command)
		gate.Paths = slices.Clone(gate.Paths)
		gate.Requires = slices.Clone(gate.Requires)
		cfg.Gates[name] = gate
	}
	cfg.Journeys.Build = slices.Clone(cfg.Journeys.Build)
	cfg.Journeys.Up = slices.Clone(cfg.Journeys.Up)
	cfg.Journeys.Clean = slices.Clone(cfg.Journeys.Clean)
	cfg.Journeys.Requires = slices.Clone(cfg.Journeys.Requires)
	cfg.Risk.Paths = slices.Clone(cfg.Risk.Paths)
	cfg.Paths = maps.Clone(cfg.Paths)
	for name, globs := range cfg.Paths {
		cfg.Paths[name] = slices.Clone(globs)
	}
	cfg.Intake.Kinds = slices.Clone(cfg.Intake.Kinds)
	cfg.Intake.BugKinds = slices.Clone(cfg.Intake.BugKinds)
	return cfg
}
