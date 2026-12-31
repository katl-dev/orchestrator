// Package target parses the configuration supplied by a target repository.
package target

import (
	"fmt"
	"maps"
	"math"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

// ConfigPath is the target configuration's path in the repository.
const ConfigPath = ".seter/target.toml"

// Config is the validated contents of .seter/target.toml. Its TOML tags define
// the exact spelling of schema keys. Names within maps are chosen by the target.
type Config struct {
	Environment Environment         `toml:"environment"`
	Commands    Commands            `toml:"commands"`
	Check       Check               `toml:"check"`
	Gates       map[string]Gate     `toml:"gates"`
	Journeys    Journeys            `toml:"journeys"`
	Agents      Agents              `toml:"agents"`
	Risk        Risk                `toml:"risk"`
	Paths       map[string][]string `toml:"paths"`
	Spread      spread.Settings     `toml:"spread"`
	Labels      Labels              `toml:"labels"`
	Priority    issues.Priority     `toml:"priority"`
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

// GitHubActionsApp is the App slug for GitHub Actions.
const GitHubActionsApp = "github-actions"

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
	// Request is nil when an attempt cannot request the gate.
	Request *GateRequest `toml:"request"`
}

// GateInput selects what a runner gate checks and where it leaves evidence.
type GateInput struct {
	Changed  []string `json:"changed"`
	Evidence string   `json:"evidence"`
	Select   []string `json:"select,omitempty"`
}

// GateRequest limits the selectors an attempt can pass to a runner gate.
type GateRequest struct {
	Select string `toml:"select"` // empty means the gate takes no selectors
	Max    int    `toml:"max"`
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
type Labels = issues.Labels

// Scope names the work seter does within the target.
type Scope struct {
	// Milestone is the title of the milestone seter works. Empty means none is
	// named, and every selected issue is admissible.
	Milestone string `toml:"milestone"`
}

// Work bounds how much work is in flight and what one item may spend.
type Work struct {
	Concurrent   int                  `toml:"concurrent"`
	ReviewRounds int                  `toml:"review_rounds"`
	Triages      int                  `toml:"triages"`
	ReadyLabel   string               `toml:"ready_label"`
	RescopeAt    issues.DollarsByRisk `toml:"rescope_at"`
	SpendCap     SpendCap             `toml:"spend_cap"`
	Grace        ByPriority           `toml:"grace"`
	SessionWait  ByPriority           `toml:"session_wait"`
}

// SpendCap is the dollars an item may spend since its last release from a
// hold, by risk class.
type SpendCap = issues.DollarsByRisk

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
	limits := issues.DefaultIssueLimits()
	return Work{
		Concurrent:   5,
		ReviewRounds: 3,
		Triages:      2,
		ReadyLabel:   "ready",
		RescopeAt:    limits.RescopeAt,
		SpendCap:     limits.SpendCap,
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

// Parse checks key spelling before decoding and validating configuration values.
func Parse(data []byte) (Config, error) {
	input := string(data)
	var root map[string]any
	if _, err := toml.Decode(input, &root); err != nil {
		return Config{}, err
	}
	if err := checkSpelling(root); err != nil {
		return Config{}, err
	}

	// The decoder leaves a key the file omits as it finds it, so decoding into
	// the starting values gives an absent key its starting value.
	cfg := Config{Release: defaultRelease(), Work: defaultWork(), Spread: spread.Defaults()}
	metadata, err := toml.Decode(input, &cfg)
	if err != nil {
		return Config{}, err
	}
	if !metadata.IsDefined("release") {
		cfg.Release = nil
	}
	// Explicit empty values for these optional fields are invalid.
	if cfg.Scope.Milestone == "" && metadata.IsDefined("scope", "milestone") {
		return Config{}, fmt.Errorf("scope.milestone must be a milestone title")
	}
	if cfg.Journeys.PassedLabel == "" && metadata.IsDefined("journeys", "passed_label") {
		return Config{}, fmt.Errorf("journeys.passed_label must be a non-empty label")
	}
	if err := cfg.validate(metadata); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// checkSpelling compares the keys in the untyped TOML tree to the schema tags
// so every struct field can be assigned by only one spelling.
func checkSpelling(root map[string]any) error {
	return checkSpellingAt(root, reflect.TypeFor[Config](), "")
}

func checkSpellingAt(value any, schema reflect.Type, prefix string) error {
	for schema.Kind() == reflect.Pointer {
		schema = schema.Elem()
	}
	switch schema.Kind() {
	case reflect.Struct, reflect.Map:
		table, ok := value.(map[string]any)
		// Custom decoders such as duration own their values, including type errors.
		if !ok || reflect.PointerTo(schema).Implements(reflect.TypeFor[toml.Unmarshaler]()) {
			return nil
		}
		for _, key := range slices.Sorted(maps.Keys(table)) {
			keyPath := toml.Key{key}.String()
			if prefix != "" {
				keyPath = prefix + "." + keyPath
			}
			child := configKeyType(schema, key)
			if child == nil {
				return fmt.Errorf("unknown target configuration key %s", keyPath)
			}
			if err := checkSpellingAt(table[key], child, keyPath); err != nil {
				return err
			}
		}
	case reflect.Slice:
		// Arrays of tables and arrays of inline tables have different shapes.
		switch entries := value.(type) {
		case []map[string]any:
			for i, entry := range entries {
				if err := checkSpellingAt(entry, schema.Elem(), fmt.Sprintf("%s[%d]", prefix, i)); err != nil {
					return err
				}
			}
		case []any:
			for i, element := range entries {
				if entry, ok := element.(map[string]any); ok {
					if err := checkSpellingAt(entry, schema.Elem(), fmt.Sprintf("%s[%d]", prefix, i)); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func configKeyType(schema reflect.Type, key string) reflect.Type {
	if schema.Kind() == reflect.Map {
		return schema.Elem()
	}
	for field := range schema.Fields() {
		if tag, ok := field.Tag.Lookup("toml"); ok && tag == key {
			return field.Type
		}
	}
	return nil
}

func (cfg Config) validate(metadata toml.MetaData) error {
	if err := sandboxlayout.ValidateCacheVariable(cfg.Environment.CacheVariable); err != nil {
		return err
	}
	for _, path := range cfg.Environment.Paths {
		if err := sandboxlayout.ValidateDevicePath(path); err != nil {
			return fmt.Errorf("environment.paths: %w", err)
		}
	}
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
	journeys := cfg.Journeys
	timeout := journeys.Timeout.Duration
	if timeout == 0 && (journeys.Build != nil || journeys.Up != nil || journeys.Clean != nil) {
		return fmt.Errorf("journeys.timeout is required")
	}
	// The lease carries journey timeouts in whole milliseconds.
	if timeout > 0 && timeout < time.Millisecond {
		return fmt.Errorf("journeys.timeout must be at least 1ms")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		gate, err := validateGate(metadata, name, cfg.Gates[name])
		if err != nil {
			return err
		}
		cfg.Gates[name] = gate
	}
	if err := ValidateGlobs("risk.paths", cfg.Risk.Paths); err != nil {
		return err
	}
	for _, class := range slices.Sorted(maps.Keys(cfg.Paths)) {
		if err := ValidateGlobs("paths."+class, cfg.Paths[class]); err != nil {
			return err
		}
	}
	if err := cfg.Spread.Validate(); err != nil {
		return err
	}
	if cfg.Release != nil {
		if err := cfg.Release.validate(); err != nil {
			return err
		}
		if cfg.Scope.Milestone == "" {
			return fmt.Errorf("scope.milestone is required with release configuration")
		}
	}
	if err := cfg.validateLabels(); err != nil {
		return err
	}
	if err := cfg.validatePriority(metadata); err != nil {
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
		{"priority.pull_request_labels", cfg.Priority.PullRequestLabels, false},
		{"labels.exclude", l.Exclude, false},
		{"labels.user_facing", l.UserFacing, false},
	}
	for _, list := range lists {
		if list.required && len(list.labels) == 0 {
			return fmt.Errorf("%s must list at least one label", list.key)
		}
	}
	if l.AreaPrefix == "" {
		return fmt.Errorf("labels.area_prefix must not be empty")
	}
	// Two spellings count as one label here whenever issues.Labels.Read matches them.
	type configuredLabel struct {
		name string
		key  string
	}
	var seen []configuredLabel
	for _, list := range lists {
		for _, label := range list.labels {
			if label == "" {
				return fmt.Errorf("%s must not list an empty label", list.key)
			}
			for _, first := range seen {
				if issues.SameLabel(label, first.name) {
					return fmt.Errorf("label %q is in both %s and %s", label, first.key, list.key)
				}
			}
			if issues.HasLabelPrefix(label, l.AreaPrefix) {
				return fmt.Errorf("%s label %q begins with labels.area_prefix %q", list.key, label, l.AreaPrefix)
			}
			seen = append(seen, configuredLabel{name: label, key: list.key})
		}
	}
	// Labels used elsewhere to mark handling or evidence cannot request a journey.
	reserved := []configuredLabel{
		{name: cfg.Journeys.PassedLabel, key: "journeys.passed_label"},
		{name: cfg.Risk.Label, key: "risk.label"},
		{name: cfg.Work.ReadyLabel, key: "work.ready_label"},
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		if label := cfg.Gates[name].Label; label != nil {
			reserved = append(reserved, configuredLabel{name: label.Name, key: "gates." + name + ".label.name"})
		}
	}
	for _, label := range l.UserFacing {
		if issues.HasLabelPrefix(label, issues.ToolPrefix+"/") {
			return fmt.Errorf("labels.user_facing label %q begins with the tool prefix %q", label, issues.ToolPrefix+"/")
		}
		for _, other := range reserved {
			if issues.SameLabel(label, other.name) {
				return fmt.Errorf("label %q is in both labels.user_facing and %s", label, other.key)
			}
		}
	}
	for _, label := range cfg.Priority.PullRequestLabels {
		if issues.SameLabel(label, issues.ActionNeededLabel) {
			return fmt.Errorf("priority.pull_request_labels cannot use the hold label %q", label)
		}
		for _, other := range reserved {
			if issues.SameLabel(label, other.name) {
				return fmt.Errorf("label %q is in both priority.pull_request_labels and %s", label, other.key)
			}
		}
	}
	return nil
}

func (cfg Config) validatePriority(metadata toml.MetaData) error {
	p := cfg.Priority
	if p.Field == "" {
		return fmt.Errorf("priority.field must not be empty")
	}
	if len(p.Options) == 0 {
		return fmt.Errorf("priority.options must list at least one option")
	}
	for i, option := range p.Options {
		if option == "" {
			return fmt.Errorf("priority.options must not list an empty option")
		}
		for _, previous := range p.Options[:i] {
			if issues.SameLabel(option, previous) {
				return fmt.Errorf("priority.options repeats option %q", option)
			}
		}
	}
	if metadata.IsDefined("priority", "found_work") {
		rank := p.Rank(p.FoundWork)
		if rank == 0 || rank == p.TopRank() {
			return fmt.Errorf("priority.found_work must name a configured option below the top priority")
		}
	}
	if metadata.IsDefined("priority", "pull_request_labels") && len(p.PullRequestLabels) != len(p.Options) {
		return fmt.Errorf("priority.pull_request_labels must list one label per priority option")
	}
	return nil
}

// validate checks the [work] table: counts are not negative, the ready label
// is named, issue limits are valid, and grace is positive.
func (w Work) validate() error {
	if w.Concurrent < 0 {
		return fmt.Errorf("work.concurrent must not be negative")
	}
	if w.ReviewRounds < 0 {
		return fmt.Errorf("work.review_rounds must not be negative")
	}
	if w.Triages < 0 {
		return fmt.Errorf("work.triages must not be negative")
	}
	if w.ReadyLabel == "" {
		return fmt.Errorf("work.ready_label must not be empty")
	}
	if err := (issues.IssueLimits{RescopeAt: w.RescopeAt, SpendCap: w.SpendCap}).Validate(); err != nil {
		return fmt.Errorf("work.%w", err)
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
// A runner gate's name must be non-empty because the empty string means no gate to the controller.
func validateGate(metadata toml.MetaData, name string, gate Gate) (Gate, error) {
	key := "gates." + name
	defined := func(field ...string) bool {
		return metadata.IsDefined(append([]string{"gates", name}, field...)...)
	}
	hasCommand, hasChecks := defined("command"), defined("checks")
	if hasCommand == hasChecks {
		return gate, fmt.Errorf("%s must have exactly one of command and checks", key)
	}
	if gate.Timeout.Duration == 0 {
		return gate, fmt.Errorf("%s.timeout is required", key)
	}
	if hasCommand {
		if name == "" {
			return gate, fmt.Errorf("gates.%q is a runner gate with an empty name; a gate name must not be empty", name)
		}
		for _, field := range []string{"checks", "label", "app"} {
			if defined(field) {
				return gate, fmt.Errorf("%s.%s belongs to a CI gate, not a runner gate", key, field)
			}
		}
		if name == issues.ReviewCheckName(issues.ToolPrefix) {
			return gate, fmt.Errorf("%s name is reserved for the review check", key)
		}
		if err := validateCommand(key+".command", gate.Command); err != nil {
			return gate, err
		}
		if request := gate.Request; request != nil {
			if defined("request", "select") {
				if request.Select == "" {
					return gate, fmt.Errorf("%s.request.select must not be empty", key)
				}
				if _, err := regexp.Compile(request.Select); err != nil {
					return gate, fmt.Errorf("%s.request.select: %w", key, err)
				}
			}
			if !defined("request", "max") {
				request.Max = 20
			} else if request.Max <= 0 {
				return gate, fmt.Errorf("%s.request.max must be positive", key)
			}
		}
		return gate, ValidateGlobs(key+".paths", gate.Paths)
	}
	for _, field := range []string{"command", "requires", "host", "request"} {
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
	if err := ValidateGlobs(key+".paths", gate.Paths); err != nil {
		return gate, err
	}
	if gate.Label != nil {
		if gate.Label.Name == "" {
			return gate, fmt.Errorf("%s.label.name must not be empty", key)
		}
		if !defined("label", "paths") {
			return gate, fmt.Errorf("%s.label.paths is required", key)
		}
		if err := ValidateGlobs(key+".label.paths", gate.Label.Paths); err != nil {
			return gate, err
		}
	}
	if gate.App == "" {
		gate.App = GitHubActionsApp
	}
	return gate, nil
}

func validateCommand(key string, args []string) error {
	if len(args) == 0 || args[0] == "" {
		return fmt.Errorf("%s must be an argument list with a non-empty program", key)
	}
	return nil
}

// ValidateGlobs checks the syntax of globs used by MatchPath.
func ValidateGlobs(key string, globs []string) error {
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

// MatchPath reports whether any glob matches the whole slash-separated path.
// A whole ** segment matches zero or more segments. Other segments use path.Match.
func MatchPath(globs []string, name string) bool {
	segments := strings.Split(name, "/")
	matched := make([]bool, len(segments)+1)
	for _, glob := range globs {
		clear(matched)
		matched[0] = true
		// matched[i] says the glob so far matches the first i path segments.
		for pattern := range strings.SplitSeq(glob, "/") {
			if pattern == "**" {
				for i := 1; i < len(matched); i++ {
					matched[i] = matched[i] || matched[i-1]
				}
				continue
			}
			for i := len(segments); i > 0; i-- {
				ok, _ := path.Match(pattern, segments[i-1])
				matched[i] = matched[i-1] && ok
			}
			matched[0] = false
		}
		if matched[len(segments)] {
			return true
		}
	}
	return false
}

// Clone returns a snapshot whose fields can be changed independently.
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
		if gate.Request != nil {
			request := *gate.Request
			gate.Request = &request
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
	cfg.Labels.UserFacing = slices.Clone(cfg.Labels.UserFacing)
	cfg.Priority.Options = slices.Clone(cfg.Priority.Options)
	cfg.Priority.PullRequestLabels = slices.Clone(cfg.Priority.PullRequestLabels)
	cfg.Labels.Exclude = slices.Clone(cfg.Labels.Exclude)
	cfg.Release = cfg.Release.clone()
	return cfg
}
