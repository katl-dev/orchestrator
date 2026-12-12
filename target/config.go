// Package target parses the configuration supplied by a target repository.
package target

import (
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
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
	Labels      Labels              `toml:"labels"`
	Intake      issues.Config       `toml:"intake"`
	Scope       Scope               `toml:"scope"`
	Work        Work                `toml:"work"`
	Queue       struct{}            `toml:"queue"`
	// Release is nil when the file has no [release] table, which leaves the
	// release cycle off.
	Release *Release `toml:"release"`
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

// defaultGateApp is the App whose check runs count for a CI gate that names none.
const defaultGateApp = "github-actions"

// Gate is either a runner gate (Command) or a CI gate (Checks); validation
// accepts exactly one form and rejects the other form's keys.
type Gate struct {
	Command  []string    `toml:"command"`
	Checks   []GateCheck `toml:"checks"`
	App      string      `toml:"app"`
	Paths    []string    `toml:"paths"`
	Label    *GateLabel  `toml:"label"`
	Requires []string    `toml:"requires"`
	Timeout  duration    `toml:"timeout"`
	// Host runs the gate as a host unit instead of in the Check sandbox.
	Host bool `toml:"host"`
}

// GateCheck names the check a CI gate waits for on pull requests whose base
// branch matches Base.
type GateCheck struct {
	Base string `toml:"base"`
	Name string `toml:"name"`
}

// GateLabel is the label a CI gate applies to a head whose change touches Paths.
type GateLabel struct {
	Name  string   `toml:"name"`
	Paths []string `toml:"paths"`
}

// Check resolves the check a CI gate names for a pull request into base: the
// first entry whose Base glob matches. It reports false when no entry matches
// or the gate is a runner gate.
func (g Gate) Check(base string) (string, bool) {
	for _, entry := range g.Checks {
		if ok, err := path.Match(entry.Base, base); err == nil && ok {
			return entry.Name, true
		}
	}
	return "", false
}

type Journeys struct {
	Build    []string         `toml:"build"`
	Up       []string         `toml:"up"`
	Clean    []string         `toml:"clean"`
	Requires []string         `toml:"requires"`
	Timeout  positiveDuration `toml:"timeout"`
	// PassedLabel is the label added to a pull request whose journey passed.
	// Empty means unset; an explicit empty value is refused in Parse.
	PassedLabel string `toml:"passed_label"`
	// BuildHost runs journeys.build as a host unit. Up and clean always are.
	BuildHost bool `toml:"build_host"`
}

type Agents struct {
	Guidance string `toml:"guidance"`
}

type Risk struct {
	Paths []string `toml:"paths"`
	Label string   `toml:"label"`
}

// Labels names the target's labels for each meaning (issues.md, Labels).
type Labels struct {
	Task       []string `toml:"task"`
	Design     []string `toml:"design"`
	Spike      []string `toml:"spike"`
	Epic       []string `toml:"epic"`
	Bug        []string `toml:"bug"`
	Priorities []string `toml:"priorities"`
	AreaPrefix string   `toml:"area_prefix"`
	Exclude    []string `toml:"exclude"`
}

// Scope names the work seter does within the target.
type Scope struct {
	// Milestone is the title of the milestone seter works. Empty means none is
	// named, and every selected issue is admissible.
	Milestone string `toml:"milestone"`
}

// Work bounds how much work is in flight and what one item may spend.
type Work struct {
	Concurrent   int        `toml:"concurrent"`
	ReviewRounds int        `toml:"review_rounds"`
	ReadyLabel   string     `toml:"ready_label"`
	SpendCap     SpendCap   `toml:"spend_cap"`
	Grace        ByPriority `toml:"grace"`
	SessionWait  ByPriority `toml:"session_wait"`
}

// SpendCap is the dollars an item may spend since its last release from a
// hold, by risk class.
type SpendCap struct {
	Ordinary float64 `toml:"ordinary"`
	Risky    float64 `toml:"risky"`
}

// ByPriority holds a duration for the top priority and one for other work.
type ByPriority struct {
	Top   duration `toml:"top"`
	Other duration `toml:"other"`
}

// defaultWork holds the design's starting values (target-repository.md, The
// file). Parse starts from them so that only the keys present are overwritten,
// which keeps an explicit zero distinct from an absent key.
func defaultWork() Work {
	minutes := func(n time.Duration) duration { return duration{n * time.Minute} }
	return Work{
		Concurrent:   5,
		ReviewRounds: 3,
		ReadyLabel:   "ready",
		SpendCap:     SpendCap{Ordinary: 20, Risky: 40},
		Grace:        ByPriority{Top: minutes(5), Other: minutes(45)},
		SessionWait:  ByPriority{Top: minutes(0), Other: minutes(15)},
	}
}

type duration struct{ time.Duration }

// UnmarshalTOML reads a Go duration string, and also a whole number of days
// written with a "d" suffix, such as "7d".
func (d *duration) UnmarshalTOML(value any) error {
	raw, ok := value.(string)
	if !ok {
		return fmt.Errorf("duration must be a string such as \"5m\"")
	}
	var (
		parsed time.Duration
		err    error
	)
	if days, found := strings.CutSuffix(raw, "d"); found && days != "" && strings.Trim(days, "0123456789") == "" {
		var n int64
		n, err = strconv.ParseInt(days, 10, 64)
		if err != nil || n > int64(math.MaxInt64/(24*time.Hour)) {
			return fmt.Errorf("duration %q is out of range", raw)
		}
		parsed = time.Duration(n) * 24 * time.Hour
	} else if parsed, err = time.ParseDuration(raw); err != nil {
		return err
	}
	if parsed < 0 {
		return fmt.Errorf("duration must not be negative")
	}
	d.Duration = parsed
	return nil
}

// positiveDuration requires each decoded value to be positive, even when the
// field is optional and its zero value represents omission.
type positiveDuration struct{ duration }

func (d *positiveDuration) UnmarshalTOML(value any) error {
	var parsed duration
	if err := parsed.UnmarshalTOML(value); err != nil {
		return err
	}
	if parsed.Duration == 0 {
		return fmt.Errorf("duration must be positive")
	}
	d.duration = parsed
	return nil
}

// Parse decodes and validates the entire target file.
func Parse(data []byte) (Config, error) {
	// The decoder leaves a key the file omits as it finds it, so decoding into
	// the starting values gives an absent key its starting value.
	cfg := Config{Release: defaultRelease(), Work: defaultWork()}
	metadata, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return Config{}, err
	}
	if !releaseTablePresent(metadata) {
		cfg.Release = nil
	} else if err := checkReleaseKeyCases(string(data)); err != nil {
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
	if err := validateHostMarkers(metadata); err != nil {
		return Config{}, err
	}
	if err := validateWorkSpelling(metadata.Keys()); err != nil {
		return Config{}, err
	}
	if err := cfg.validate(metadata); err != nil {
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

// workKeys is every key the [work] table accepts, spelled as in the file.
var workKeys = map[string]bool{
	"work": true, "work.concurrent": true, "work.review_rounds": true, "work.ready_label": true,
	"work.spend_cap": true, "work.spend_cap.ordinary": true, "work.spend_cap.risky": true,
	"work.grace": true, "work.grace.top": true, "work.grace.other": true,
	"work.session_wait": true, "work.session_wait.top": true, "work.session_wait.other": true,
}

// validateWorkSpelling rejects a work key whose case differs from the schema's.
// The decoder matches field names case-insensitively, so two spellings of one
// key would write the same field in an unspecified order.
func validateWorkSpelling(keys []toml.Key) error {
	for _, key := range keys {
		if len(key) == 0 || !strings.EqualFold(key[0], "work") {
			continue
		}
		if !workKeys[key.String()] {
			return fmt.Errorf("unknown target configuration key %s", key)
		}
	}
	return nil
}

func (cfg Config) validate(metadata toml.MetaData) error {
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
		gate, err := validateGate(metadata, name, cfg.Gates[name])
		if err != nil {
			return err
		}
		cfg.Gates[name] = gate
	}
	if err := validateGlobs("risk.paths", cfg.Risk.Paths); err != nil {
		return err
	}
	for _, class := range slices.Sorted(maps.Keys(cfg.Paths)) {
		if err := validateGlobs("paths."+class, cfg.Paths[class]); err != nil {
			return err
		}
	}
	if cfg.Release != nil {
		if err := cfg.Release.validate(); err != nil {
			return err
		}
	}
	if err := cfg.validateLabels(); err != nil {
		return err
	}
	return cfg.Work.validate()
}

// validateLabels gives each label of the target at most one meaning.
func (cfg Config) validateLabels() error {
	l := cfg.Labels
	lists := []struct {
		key      string
		labels   []string
		required bool
	}{
		{"labels.task", l.Task, false},
		{"labels.design", l.Design, true},
		{"labels.spike", l.Spike, true},
		{"labels.epic", l.Epic, false},
		{"labels.bug", l.Bug, true},
		{"labels.priorities", l.Priorities, true},
		{"labels.exclude", l.Exclude, false},
	}
	for _, list := range lists {
		if list.required && len(list.labels) == 0 {
			return fmt.Errorf("%s must list at least one label", list.key)
		}
	}
	if l.AreaPrefix == "" {
		return fmt.Errorf("labels.area_prefix must not be empty")
	}
	// GitHub label names are case-insensitive, so two spellings are one label.
	seen := map[string]string{}
	prefix := strings.ToLower(l.AreaPrefix)
	for _, list := range lists {
		for _, label := range list.labels {
			if label == "" {
				return fmt.Errorf("%s must not list an empty label", list.key)
			}
			folded := strings.ToLower(label)
			if first, ok := seen[folded]; ok {
				return fmt.Errorf("label %q is in both %s and %s", label, first, list.key)
			}
			seen[folded] = list.key
			if strings.HasPrefix(folded, prefix) {
				return fmt.Errorf("%s label %q begins with labels.area_prefix %q", list.key, label, l.AreaPrefix)
			}
		}
	}
	return nil
}

// validate checks the [work] table: counts are not negative, the ready label
// is named, spend caps are finite and non-negative, and grace is positive.
func (w Work) validate() error {
	if w.Concurrent < 0 {
		return fmt.Errorf("work.concurrent must not be negative")
	}
	if w.ReviewRounds < 0 {
		return fmt.Errorf("work.review_rounds must not be negative")
	}
	if w.ReadyLabel == "" {
		return fmt.Errorf("work.ready_label must not be empty")
	}
	if !validDollars(w.SpendCap.Ordinary) {
		return fmt.Errorf("work.spend_cap.ordinary must be a finite, non-negative amount")
	}
	if !validDollars(w.SpendCap.Risky) {
		return fmt.Errorf("work.spend_cap.risky must be a finite, non-negative amount")
	}
	// A zero grace would expire a lease the moment it is granted.
	if w.Grace.Top.Duration == 0 {
		return fmt.Errorf("work.grace.top must be positive")
	}
	if w.Grace.Other.Duration == 0 {
		return fmt.Errorf("work.grace.other must be positive")
	}
	return nil
}

// validateGate decides the gate's form from the keys the file defines, not from
// their values, so an empty list is reported as itself. It returns the gate
// with its defaults applied.
func validateGate(metadata toml.MetaData, name string, gate Gate) (Gate, error) {
	key := "gates." + name
	defined := func(field ...string) bool { return keyDefined(metadata, name, field...) }
	hasCommand, hasChecks := defined("command"), defined("checks")
	if hasCommand == hasChecks {
		return gate, fmt.Errorf("%s must have exactly one of command and checks", key)
	}
	if gate.Timeout.Duration == 0 {
		return gate, fmt.Errorf("%s.timeout is required", key)
	}
	if hasCommand {
		for _, field := range []string{"checks", "label", "app"} {
			if defined(field) {
				return gate, fmt.Errorf("%s.%s belongs to a CI gate, not a runner gate", key, field)
			}
		}
		if err := validateCommand(key+".command", gate.Command); err != nil {
			return gate, err
		}
		return gate, validateGlobs(key+".paths", gate.Paths)
	}
	for _, field := range []string{"command", "requires"} {
		if defined(field) {
			return gate, fmt.Errorf("%s.%s belongs to a runner gate, not a CI gate", key, field)
		}
	}
	if len(gate.Checks) == 0 {
		return gate, fmt.Errorf("%s.checks must be a non-empty list", key)
	}
	for i, entry := range gate.Checks {
		entryKey := fmt.Sprintf("%s.checks[%d]", key, i)
		if entry.Name == "" {
			return gate, fmt.Errorf("%s.name must not be empty", entryKey)
		}
		if entry.Base == "" {
			return gate, fmt.Errorf("%s.base must not be empty", entryKey)
		}
		// A base is one branch glob; Match checks the pattern's syntax even on a mismatch.
		if _, err := path.Match(entry.Base, ""); err != nil {
			return gate, fmt.Errorf("%s.base glob %q: %w", entryKey, entry.Base, err)
		}
	}
	if err := validateGlobs(key+".paths", gate.Paths); err != nil {
		return gate, err
	}
	if gate.Label != nil {
		if gate.Label.Name == "" {
			return gate, fmt.Errorf("%s.label.name must not be empty", key)
		}
		if !defined("label", "paths") {
			return gate, fmt.Errorf("%s.label.paths is required", key)
		}
		if err := validateGlobs(key+".label.paths", gate.Label.Paths); err != nil {
			return gate, err
		}
	}
	if gate.App == "" {
		gate.App = defaultGateApp
	}
	return gate, nil
}

// keyDefined reports whether the file defines gates.<gate>.<field...>, as a
// key or as the table a dotted key such as label.name implies. The decoder
// matches the gates table and struct fields case-insensitively, so presence
// does too; the gate's own name is a map key and matches exactly.
// MetaData.IsDefined is case-sensitive and would disagree with what was decoded.
func keyDefined(metadata toml.MetaData, gate string, field ...string) bool {
	want := append([]string{"gates", gate}, field...)
	for _, key := range metadata.Keys() {
		if len(key) < len(want) || key[1] != gate {
			continue
		}
		match := true
		for i := range want {
			if i != 1 {
				match = match && strings.EqualFold(key[i], want[i])
			}
		}
		if match {
			return true
		}
	}
	return false
}

func validDollars(v float64) bool {
	return v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v)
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
		gate.Checks = slices.Clone(gate.Checks)
		if gate.Label != nil {
			label := *gate.Label
			label.Paths = slices.Clone(label.Paths)
			gate.Label = &label
		}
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
	cfg.Labels.Task = slices.Clone(cfg.Labels.Task)
	cfg.Labels.Design = slices.Clone(cfg.Labels.Design)
	cfg.Labels.Spike = slices.Clone(cfg.Labels.Spike)
	cfg.Labels.Epic = slices.Clone(cfg.Labels.Epic)
	cfg.Labels.Bug = slices.Clone(cfg.Labels.Bug)
	cfg.Labels.Priorities = slices.Clone(cfg.Labels.Priorities)
	cfg.Labels.Exclude = slices.Clone(cfg.Labels.Exclude)
	cfg.Release = cfg.Release.clone()
	return cfg
}

// validateHostMarkers requires exact marker names and rejects table aliases
// that could change host placement in decode order. Table names match struct
// fields case-insensitively, while gate names are exact map keys. Decoding
// another table for the same gate replaces its entire value, including Host.
func validateHostMarkers(metadata toml.MetaData) error {
	gateTables := make(map[string]string)
	buildHostDefined := false
	for _, key := range metadata.Keys() {
		switch {
		case len(key) >= 2 && strings.EqualFold(key[0], "gates"):
			table, name := key[0], key[1]
			if len(key) == 3 && strings.EqualFold(key[2], "host") && key[2] != "host" {
				return fmt.Errorf("unknown target configuration key %s", key)
			}
			if previous, ok := gateTables[name]; !ok {
				gateTables[name] = table
			} else if previous != table && (metadata.IsDefined(previous, name, "host") || metadata.IsDefined(table, name, "host")) {
				return fmt.Errorf("%s is ambiguous across table spellings", toml.Key{"gates", name, "host"})
			}
		case len(key) == 2 && strings.EqualFold(key[0], "journeys") && strings.EqualFold(key[1], "build_host"):
			if key[1] != "build_host" {
				return fmt.Errorf("unknown target configuration key %s", key)
			}
			if buildHostDefined {
				return fmt.Errorf("journeys.build_host is set more than once")
			}
			buildHostDefined = true
		}
	}
	return nil
}
