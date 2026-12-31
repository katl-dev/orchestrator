// Package config loads and validates kindling's configuration file.
package config

import (
	_ "embed"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	rolefiles "github.com/katl-dev/orchestrator/kindling/roles"
	"github.com/katl-dev/orchestrator/review/spread"
	roletemplates "github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// example is the configuration an operator starts from. It also supplies every
// required role that the operator's file leaves out, so a build that adds a
// role runs on a file written before it.
//
//go:embed kindling.example.toml
var example string

type Config struct {
	Repo         string   `toml:"repo"`
	StateDir     string   `toml:"state_dir"`
	PollInterval Duration `toml:"poll_interval"`
	Slots        int      `toml:"slots"`

	GitHub       GitHub              `toml:"github"`
	IssueStatus  IssueStatus         `toml:"issue_status"`
	Architecture Architecture        `toml:"architecture"`
	Spread       spread.Settings     `toml:"spread"`
	Issues       Issues              `toml:"issues"`
	Limits       Limits              `toml:"limits"`
	Commands     Commands            `toml:"commands"`
	Environment  Environment         `toml:"environment"`
	Self         Self                `toml:"self"`
	Scratch      Scratch             `toml:"scratch"`
	Merge        Merge               `toml:"merge"`
	Risk         Risk                `toml:"risk"`
	Harnesses    map[string]Harness  `toml:"harnesses"` // keyed by harness name
	Models       map[string]Model    `toml:"models"`    // keyed by "harness/alias"
	Roles        map[string]RoleSpec `toml:"roles"`

	// References maps names to read-only checkouts of other repositories.
	// Planner and designer attempts see them at /references/<name>.
	// Kindling never updates them.
	References map[string]string `toml:"references"`

	// Instructions holds each role's instructions, read at load from the
	// operator's files, never from a work item's commit.
	Instructions map[string]string `toml:"-"`
	// Templates holds the role template of each role that runs on one, read
	// from the binary. The role's result schema derives from it, and its
	// Instructions begin with the template's text.
	Templates map[string]*roletemplates.Template `toml:"-"`
	// Warnings name what the file sets and this build ignores.
	Warnings []string `toml:"-"`
	// Path is the file the configuration was loaded from, which a reload
	// reads again.
	Path string `toml:"-"`
}

type GitHub struct {
	Trusted    []string `toml:"trusted"`
	AppID      int64    `toml:"app_id"`
	PrivateKey string   `toml:"private_key"`
}

// IssueStatus configures the optional native issue status display.
type IssueStatus struct {
	Waiting    string `toml:"waiting"`
	InProgress string `toml:"in_progress"`
	InReview   string `toml:"in_review"`
}

// Options names the configured status for each display bucket.
func (s IssueStatus) Options() map[string]string {
	return map[string]string{"waiting": s.Waiting, "in_progress": s.InProgress, "in_review": s.InReview}
}

func (s IssueStatus) Enabled() bool { return s != (IssueStatus{}) }

// Scratch describes an optional private repository for investigation experiments.
type Scratch struct {
	Repo   string            `toml:"repo"`   // owner/name of a private, empty repository
	Tokens map[string]string `toml:"tokens"` // account name to token file path
}

var (
	scratchAccount = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	scratchRepo    = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
)

type Issues struct {
	// UserFacing marks a source whose replacement must carry its workflow.
	UserFacing []string `toml:"user_facing"`

	// Labels an issue must all carry to be worked on.
	Labels []string `toml:"labels"`
	// Labels that keep an issue from being worked on, even when it carries
	// every label in Labels.
	Exclude []string `toml:"exclude"`
	// DesignLabel marks issues worked by the designer. A design is selected
	// with an explicit scheduling priority or when selected work waits on it.
	DesignLabel string `toml:"design_label"`
	// DesignKind identifies designs for the dead-end report.
	DesignKind string `toml:"design_kind"`
	// SpikeLabel marks issues worked by the investigator and labels filed spike drafts.
	SpikeLabel string `toml:"spike_label"`
}

// Self describes kindling's own code in the target repository.
type Self struct {
	// MaintainerMerges keeps kindling from merging a pull request that changes
	// one of Paths until a trusted login approves it, because kindling runs
	// outside the sandbox. When false, Paths is empty and kindling merges such
	// a pull request like any other.
	MaintainerMerges bool `toml:"maintainer_merges"`
	// Paths hold kindling and the role templates it runs on. While
	// MaintainerMerges is set, Load always includes "kindling/" and "roles/".
	Paths []string `toml:"paths"`
	// Sources names what the binary is built from. An empty list disables
	// the rebuild rule.
	Sources []string `toml:"sources"`
	// Update has kindling build the default branch and switch to it by itself.
	// It needs Sources, and takes the harness versions and the role
	// instructions from the build.
	Update bool `toml:"update"`
	// Rebuild holds the steps printed for the maintainer when Update is false.
	Rebuild []string `toml:"rebuild"`
}

// selfPaths are always maintainer-merged while Self.MaintainerMerges is set:
// kindling itself, and the templates whose text and result schema it runs.
var selfPaths = []string{"kindling/", "roles/"}

type Merge struct {
	// Queue is switched together with the merge-queue rule on the default branch.
	Queue bool `toml:"queue"`
}

// Risk configures the pathspecs and label that mark a risky change.
type Risk struct {
	Paths []string `toml:"paths"`
	Label string   `toml:"label"`
}

// Architecture configures the architectural review: which paths and added
// lines trigger the scout, when later heads are judged, where designs live,
// and the duplication marker.
type Architecture struct {
	Code       []string `toml:"code"`
	Tests      []string `toml:"tests"`
	Comments   []string `toml:"comments"`
	Docs       []string `toml:"docs"`
	MinAdded   int      `toml:"min_added"`
	RerunLines int      `toml:"rerun_lines"`
	Marker     string   `toml:"marker"`
}

// Classify supplies the configured path classes for spread measurement.
func (a Architecture) Classify(path string) spread.Class {
	return spread.Classify(target.MatchPath(a.Code, path), target.MatchPath(a.Tests, path), target.MatchPath(a.Docs, path))
}

type Limits struct {
	RescopeAt       issues.DollarsByRisk `toml:"rescope_at"`
	SpendCap        issues.DollarsByRisk `toml:"spend_cap"`
	Reloads         int                  `toml:"reloads"`
	HandoverTimeout Duration             `toml:"handover_timeout"`
	Rounds          int                  `toml:"rounds"`   // check and fix rounds within one attempt
	Attempts        int                  `toml:"attempts"` // base author or planner allowance between releases
	// ReviewRounds is how many reviews may ask for changes before the issue
	// goes to triage instead of the implementer trying again.
	ReviewRounds   int      `toml:"review_rounds"`
	AttemptTimeout Duration `toml:"attempt_timeout"` // runtime of one harness run
	// Triages limits ordinary triage attempts between releases after credit
	// for up to four landed splits. Zero allows only final triage.
	Triages int `toml:"triages"`
	// FiledDrafts is the most drafts one filing may hold.
	FiledDrafts int `toml:"filed_drafts"`
	// AuthorFollowUps is the most follow-ups an issue may have in force: an
	// implementer's result alone, or with the fixers' that add to it; zero allows
	// none.
	AuthorFollowUps int `toml:"author_followups"`
	// OpenPRs caps the open pull requests that kindling would merge itself and
	// counts first implementations from their start. Zero means no cap.
	OpenPRs int `toml:"open_prs"`
	// PlannedAhead holds first plans when enough ready implementations of at
	// least their priority await the open pull request cap. Zero disables it.
	PlannedAhead int `toml:"planned_ahead"`
}

// Commands are the target repository's own tools, run in its development
// shell at the work item's commit.
type Commands struct {
	Prepare []string `toml:"prepare"` // with network, before the agent starts
	Check   []string `toml:"check"`   // without network
	// Refresh runs with network after each implementer turn, before the
	// checks, to fetch the dependencies the turn declared.
	Refresh []string `toml:"refresh"`
	// Fix commands rewrite the worktree mechanically, such as a formatter.
	// They run without network before every check, so what they can repair
	// never costs a model round; a fix command that fails is left for the
	// check to report.
	Fix [][]string `toml:"fix"`
}

type Environment struct {
	CacheVariable string `toml:"cache_variable"`
}

// Harness pins the installed version and gives the sign-in location. What auth names
// is the adapter's business.
type Harness struct {
	Version string `toml:"version"` // required of the packaged harness; empty accepts any
	Auth    string `toml:"auth"`
}

type Model struct {
	ID     string      `toml:"id"`
	Family string      `toml:"family"`
	Price  agent.Price `toml:"price"`
}

type RoleSpec struct {
	Web          bool     `toml:"web"`
	Instructions string   `toml:"instructions"` // path relative to the config file; empty for the built-in ones
	Profiles     []string `toml:"profiles"`     // in escalation order
	// Paths are git glob patterns for the files the role's change may touch;
	// empty means any.
	Paths []string `toml:"paths"`
}

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	d.Duration = v
	return err
}

// Load reads and validates the file. caps holds the capabilities of each
// harness kindling has an adapter for.
func Load(path string, caps map[string]agent.Capabilities) (*Config, error) {
	issueLimits := issues.DefaultIssueLimits()
	c := &Config{
		Path:         path,
		PollInterval: Duration{2 * time.Minute},
		Slots:        2,
		Limits:       Limits{RescopeAt: issueLimits.RescopeAt, SpendCap: issueLimits.SpendCap, Reloads: 2, HandoverTimeout: Duration{5 * time.Minute}, Rounds: 3, Attempts: 4, ReviewRounds: 3, AttemptTimeout: Duration{45 * time.Minute}, Triages: 2, FiledDrafts: 20, AuthorFollowUps: 3},
		Architecture: Architecture{MinAdded: 1, RerunLines: 700, Marker: "Deliberate duplication:"},
		Spread:       spread.Defaults(),
		Issues:       Issues{DesignLabel: "kind/design", DesignKind: "kind/design", SpikeLabel: "kind/spike"},
		Self:         Self{MaintainerMerges: true},
		StateDir:     "~/.local/share/kindling",
	}
	meta, err := toml.DecodeFile(path, c)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	// The file and the build change at different times, so a setting that only
	// another build knows must not stop this one. The warning also shows a
	// misspelt key, whose setting stays at the default.
	for _, key := range meta.Undecoded() {
		switch key.String() {
		case "github.maintainer", "issues.authors":
			return nil, fmt.Errorf("%s: github.maintainer and issues.authors were replaced by github.trusted", path)
		}
		c.Warnings = append(c.Warnings, fmt.Sprintf("%s: this build has no setting %s and ignores it", path, key))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Roles)) {
		if !slices.Contains(roles, name) {
			c.Warnings = append(c.Warnings, fmt.Sprintf("%s: this build has no role %s and ignores it", path, name))
			delete(c.Roles, name)
		}
	}
	if err := c.addMissingRoles(); err != nil {
		return nil, err
	}
	c.StateDir = expandHome(c.StateDir)
	c.GitHub.PrivateKey, err = resolveConfigPath(path, c.GitHub.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%s: github.private_key: %w", path, err)
	}
	if c.Self.MaintainerMerges {
		for _, p := range selfPaths {
			if !slices.Contains(c.Self.Paths, p) {
				c.Self.Paths = append(c.Self.Paths, p)
			}
		}
	}
	for name, h := range c.Harnesses {
		h.Auth = expandHome(h.Auth)
		c.Harnesses[name] = h
	}
	for name, p := range c.References {
		p, err = resolveConfigPath(path, p)
		if err != nil {
			return nil, fmt.Errorf("%s: references.%q: %w", path, name, err)
		}
		c.References[name] = p
	}
	for name, p := range c.Scratch.Tokens {
		p, err = resolveConfigPath(path, p)
		if err != nil {
			return nil, fmt.Errorf("%s: scratch.tokens.%q: %w", path, name, err)
		}
		c.Scratch.Tokens[name] = p
	}
	if err := c.validate(caps, meta); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	c.Instructions = map[string]string{}
	for name, r := range c.Roles {
		b, err := readInstructions(path, name, r.Instructions)
		if err != nil {
			return nil, fmt.Errorf("role %s: %w", name, err)
		}
		c.Instructions[name] = string(b)
	}
	// A templated role's instructions are the template's text followed by what
	// kindling adds. The sandbox rendering of the text names folders kindling
	// does not mount, so it is not used.
	c.Templates = map[string]*roletemplates.Template{}
	for name, template := range templateOf {
		t, err := roletemplates.Load(template)
		if err != nil {
			return nil, fmt.Errorf("role %s: %w", name, err)
		}
		if name == RoleDesignReviewer {
			const heading = "\n## Titles and criteria\n"
			_, shared, ok := strings.Cut(t.Body, heading)
			if !ok {
				return nil, fmt.Errorf("role %s: reviewer template lacks ## Titles and criteria", name)
			}
			criteria, err := rolefiles.Files.ReadFile(name + ".md")
			if err != nil {
				return nil, fmt.Errorf("role %s: %w", name, err)
			}
			t.Body = strings.TrimRight(string(criteria), "\n") + "\n" + heading + shared
		}
		c.Templates[name] = t
		c.Instructions[name] = t.CommonBody + "\n\n" + t.Body + "\n\n" + c.Instructions[name]
		if name == RoleImplementer {
			// Kindling has ordinary delivery and result repair, but no separate
			// workflow discovery turn. This applies to custom supplements too.
			c.Instructions[name] += "\n\n" +
				"In Kindling, workflow-only results are unsupported. Complete delivery within the turn. " +
				"Check the public operator route before editing, and if you discover or correct a route, " +
				"use it to finish the work and explain the resulting route in the delivery summary. " +
				"Always return null for the top-level workflow property and never return status workflow. " +
				"Follow-up workflows still have their usual contract. If you cannot settle the public contract, stop with a typed need."
		}
	}
	return c, nil
}

// addMissingRoles configures each required role the file leaves out as the
// example does, on the harnesses the file signs in to, with the example's
// models where the file has none under the same alias.
func (c *Config) addMissingRoles() error {
	var defaults Config
	if _, err := toml.Decode(example, &defaults); err != nil {
		return fmt.Errorf("built-in configuration: %w", err)
	}
	for _, name := range roles {
		if _, ok := c.Roles[name]; ok || slices.Contains(optionalRoles, name) {
			continue
		}
		role := defaults.Roles[name]
		if name == RoleRequirementJudge {
			role.Profiles = slices.Clone(c.Roles[RoleDesigner].Profiles)
			c.Roles[name] = role
			continue
		}
		role.Profiles = slices.DeleteFunc(role.Profiles, func(s string) bool {
			p, err := agent.ParseProfile(s)
			return err == nil && c.Harnesses[p.Harness].Auth == ""
		})
		for _, s := range role.Profiles {
			p, err := agent.ParseProfile(s)
			if err != nil {
				return fmt.Errorf("built-in configuration: role %s: %w", name, err)
			}
			if _, ok := c.Models[p.ModelAlias()]; !ok {
				if c.Models == nil {
					c.Models = map[string]Model{}
				}
				c.Models[p.ModelAlias()] = defaults.Models[p.ModelAlias()]
			}
		}
		if c.Roles == nil {
			c.Roles = map[string]RoleSpec{}
		}
		c.Roles[name] = role
	}
	return nil
}

// checkUpdate refuses settings that a switch to a newer build would leave
// behind: they would stop the switch or pair the build with older instructions.
func (c *Config) checkUpdate() error {
	if !c.Self.Update {
		return nil
	}
	if len(c.Self.Sources) == 0 {
		return fmt.Errorf("self.update needs self.sources")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Harnesses)) {
		if c.Harnesses[name].Version != "" {
			return fmt.Errorf("[harnesses.%s] leave out version while self.update is true; the build supplies the harness", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Roles)) {
		if c.Roles[name].Instructions != "" {
			return fmt.Errorf("[roles.%s] leave out instructions while self.update is true; the build supplies them", name)
		}
	}
	return nil
}

// readInstructions reads the file a role's setting names, or the built-in
// instructions when it names none.
func readInstructions(configPath, role, p string) ([]byte, error) {
	if p == "" {
		if instructions := Declared(role).Instructions; instructions != "" {
			role = instructions
		}
		return rolefiles.Files.ReadFile(role + ".md")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(filepath.Dir(configPath), p)
	}
	return os.ReadFile(p)
}

// validate rejects any setting a harness would silently ignore, so a role can
// never run on a profile other than the one configured.
func (c *Config) validate(caps map[string]agent.Capabilities, meta toml.MetaData) error {
	if !strings.Contains(c.Repo, "/") {
		return fmt.Errorf("repo must be owner/name, got %q", c.Repo)
	}
	if len(c.GitHub.Trusted) == 0 {
		return fmt.Errorf("github.trusted must contain at least one login")
	}
	for _, login := range c.GitHub.Trusted {
		if strings.TrimSpace(login) == "" {
			return fmt.Errorf("github.trusted must not contain blank logins")
		}
	}
	if c.GitHub.AppID <= 0 {
		return fmt.Errorf("github.app_id must be positive")
	}
	if c.GitHub.PrivateKey == "" {
		return fmt.Errorf("github.private_key is required")
	}
	if err := validateKeyLocation(c.StateDir, c.GitHub.PrivateKey); err != nil {
		return err
	}
	if c.IssueStatus.Enabled() {
		options := c.IssueStatus.Options()
		for _, key := range slices.Sorted(maps.Keys(options)) {
			if strings.TrimSpace(options[key]) == "" {
				return fmt.Errorf("issue_status.%s is required", key)
			}
		}
	}
	if c.Scratch.Repo == "" && len(c.Scratch.Tokens) > 0 {
		return fmt.Errorf("scratch.repo is required when scratch.tokens is set")
	}
	if repo := c.Scratch.Repo; repo != "" && (!scratchRepo.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") || strings.EqualFold(repo, c.Repo)) {
		return fmt.Errorf("scratch.repo must name a separate owner/name repository, got %q", repo)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Scratch.Tokens)) {
		if !scratchAccount.MatchString(name) {
			return fmt.Errorf("scratch.tokens.%q: invalid account name", name)
		}
		info, err := os.Stat(c.Scratch.Tokens[name])
		if err != nil {
			return fmt.Errorf("scratch.tokens.%q: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("scratch.tokens.%q: token must be a regular file", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Scratch.Tokens)) {
		if !scratchAccount.MatchString(name) {
			return fmt.Errorf("scratch.tokens.%q: invalid account name", name)
		}
		info, err := os.Stat(c.Scratch.Tokens[name])
		if err != nil {
			return fmt.Errorf("scratch.tokens.%q: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("scratch.tokens.%q: token must be a regular file", name)
		}
	}
	if c.Slots < 1 || c.Limits.Rounds < 1 || c.Limits.Attempts < 1 || c.Limits.ReviewRounds < 1 || c.Limits.FiledDrafts < 1 {
		return fmt.Errorf("slots and every count in limits must be positive")
	}
	if !c.Self.MaintainerMerges && len(c.Self.Paths) > 0 {
		return fmt.Errorf("self.paths has no effect when self.maintainer_merges is false")
	}
	if len(c.Architecture.Code) == 0 || c.Architecture.MinAdded < 1 || strings.TrimSpace(c.Architecture.Marker) == "" {
		return fmt.Errorf("architecture requires code patterns, a positive min_added and a marker")
	}
	if c.Architecture.RerunLines < 0 {
		return fmt.Errorf("architecture.rerun_lines must not be negative")
	}
	if err := c.Spread.Validate(); err != nil {
		return err
	}
	for _, prefix := range c.Architecture.Comments {
		if strings.TrimSpace(prefix) == "" {
			return fmt.Errorf("architecture requires nonblank comment prefixes")
		}
	}
	if err := checkPaths("self.paths", c.Self.Paths); err != nil {
		return err
	}
	if err := checkPaths("self.sources", c.Self.Sources); err != nil {
		return err
	}
	if err := c.checkUpdate(); err != nil {
		return err
	}
	if err := checkPaths("risk.paths", c.Risk.Paths); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.References)) {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return fmt.Errorf("references.%q: name must be a single path component", name)
		}
		p := c.References[name]
		info, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("references.%q: %w", name, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("references.%q: %q is not a directory", name, p)
		}
	}
	if err := (issues.IssueLimits{RescopeAt: c.Limits.RescopeAt, SpendCap: c.Limits.SpendCap}).Validate(); err != nil {
		return fmt.Errorf("limits.%w", err)
	}
	if c.Limits.Reloads < 0 {
		return fmt.Errorf("limits.reloads must not be negative")
	}
	if c.Limits.HandoverTimeout.Duration <= 0 {
		return fmt.Errorf("limits.handover_timeout must be positive")
	}
	for _, group := range []struct {
		name  string
		paths []string
	}{
		{"architecture.code", c.Architecture.Code},
		{"architecture.tests", c.Architecture.Tests},
		{"architecture.docs", c.Architecture.Docs},
	} {
		if err := checkPaths(group.name, group.paths); err != nil {
			return err
		}
		if err := target.ValidateGlobs(group.name, group.paths); err != nil {
			return err
		}
	}
	if c.Limits.AuthorFollowUps < 0 {
		return fmt.Errorf("limits.author_followups must not be negative")
	}
	if c.Limits.OpenPRs < 0 {
		return fmt.Errorf("limits.open_prs must not be negative")
	}
	if c.Limits.PlannedAhead < 0 {
		return fmt.Errorf("limits.planned_ahead must not be negative")
	}
	if len(c.Commands.Check) == 0 {
		return fmt.Errorf("commands.check is required")
	}
	// Aliases for the same model must agree on its family so selection and
	// review disclosures use the same identity.
	aliasOf := map[string]string{} // the first alias seen for each model ID
	for _, alias := range slices.Sorted(maps.Keys(c.Models)) {
		m := c.Models[alias]
		if m.ID == "" {
			return fmt.Errorf("model %s needs an id", alias)
		}
		if first, ok := aliasOf[m.ID]; !ok {
			aliasOf[m.ID] = alias
		} else if other := c.Models[first].Family; other != m.Family {
			return fmt.Errorf("models %s and %s share the id %q and declare the families %q and %q", first, alias, m.ID, other, m.Family)
		}
		if m.Price == (agent.Price{}) &&
			!meta.IsDefined("models", alias, "price", "input") &&
			!meta.IsDefined("models", alias, "price", "output") &&
			!meta.IsDefined("models", alias, "price", "cache_read") &&
			!meta.IsDefined("models", alias, "price", "cache_write") {
			return fmt.Errorf("model %s has no price", alias)
		}
		for _, rate := range []struct {
			key   string
			value float64
		}{
			{"input", m.Price.Input},
			{"output", m.Price.Output},
			{"cache_read", m.Price.CacheRead},
			{"cache_write", m.Price.CacheWrite},
		} {
			// Reject NaN as well as negative rates.
			if !(rate.value >= 0) {
				return fmt.Errorf("model %s: price.%s must be non-negative", alias, rate.key)
			}
		}
	}
	for _, role := range roles {
		r, ok := c.Roles[role]
		if !ok && slices.Contains(optionalRoles, role) {
			continue
		}
		if !ok || len(r.Profiles) == 0 {
			return fmt.Errorf("role %s needs at least one profile", role)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Roles)) {
		r := c.Roles[name]
		decl := Declared(name)
		if r.Web && decl.Judges {
			return fmt.Errorf("roles.%s.web: a role that judges a change has no web tools", name)
		}
		if decl.SpansFamilies && !spansFamilies(r.Profiles, c.Models) {
			return fmt.Errorf("role %q: profiles must span two model families", name)
		}
		for _, s := range r.Profiles {
			p, err := agent.ParseProfile(s)
			if err != nil {
				return fmt.Errorf("role %s: %w", name, err)
			}
			cp, ok := caps[p.Harness]
			if !ok {
				return fmt.Errorf("role %s: profile %s: unknown harness %q", name, s, p.Harness)
			}
			if h := c.Harnesses[p.Harness]; h.Auth == "" {
				return fmt.Errorf("role %s: profile %s: [harnesses.%s] needs auth", name, s, p.Harness)
			}
			m, ok := c.Models[p.ModelAlias()]
			if !ok {
				return fmt.Errorf("role %s: profile %s: no model %q in [models]", name, s, p.ModelAlias())
			}
			if strings.TrimSpace(m.Family) == "" {
				return fmt.Errorf("role %s: profile %s: model %q has no family", name, s, m.ID)
			}
			if !slices.Contains(cp.Efforts, p.Effort) {
				return fmt.Errorf("role %s: profile %s: %s does not support effort %q", name, s, p.Harness, p.Effort)
			}
		}
	}
	// Models no role references need a family too.
	for _, alias := range slices.Sorted(maps.Keys(c.Models)) {
		if strings.TrimSpace(c.Models[alias].Family) == "" {
			return fmt.Errorf("model %s needs a family", alias)
		}
	}
	return nil
}

// spansFamilies reports whether the profiles name models of two families, so a
// judge can differ in family from whoever wrote the head. Unknown models are
// rejected by the profile checks that run after this one.
func spansFamilies(profiles []string, models map[string]Model) bool {
	var seen []string
	for _, s := range profiles {
		p, err := agent.ParseProfile(s)
		if err != nil {
			continue
		}
		if f := models[p.ModelAlias()].Family; f != "" && !slices.Contains(seen, f) {
			seen = append(seen, f)
		}
	}
	return len(seen) >= 2
}

func checkPaths(key string, paths []string) error {
	for _, p := range paths {
		// A leading colon is git pathspec magic, which can exclude paths.
		if p == "" || strings.HasPrefix(p, ":") {
			return fmt.Errorf("%s: %q is not a path", key, p)
		}
	}
	return nil
}

// UsedHarnesses returns the harnesses some role's profile names.
func (c *Config) UsedHarnesses() []string {
	var used []string
	for _, r := range c.Roles {
		for _, s := range r.Profiles {
			p, _ := agent.ParseProfile(s)
			if !slices.Contains(used, p.Harness) {
				used = append(used, p.Harness)
			}
		}
	}
	slices.Sort(used)
	return used
}

// Profile resolves a profile string that validation has accepted.
func (c *Config) Profile(s string) (agent.Profile, Model) {
	p, _ := agent.ParseProfile(s)
	return p, c.Models[p.ModelAlias()]
}

// Price returns the price of a model ID, and false when no configured model
// has that ID. If aliases share an ID, the first alias by name supplies its rate.
func (c *Config) Price(modelID string) (agent.Price, bool) {
	for _, alias := range slices.Sorted(maps.Keys(c.Models)) {
		m := c.Models[alias]
		if m.ID == modelID {
			return m.Price, true
		}
	}
	return agent.Price{}, false
}

// HostPaths returns the paths outside the Nix store that a run with this
// configuration writes and those it only reads. A folder stands for a file that
// another program may replace by renaming, because a mount of the file itself
// would keep showing the old one: a sign-in, and this configuration.
func (c *Config) HostPaths() (write, read []string, err error) {
	write = []string{c.StateDir}
	for _, name := range c.UsedHarnesses() {
		auth := c.Harnesses[name].Auth
		info, err := os.Stat(auth)
		if err != nil {
			return nil, nil, fmt.Errorf("%s sign-in: %w", name, err)
		}
		if !info.IsDir() {
			auth = filepath.Dir(auth)
		}
		write = append(write, auth)
	}
	read = []string{filepath.Dir(c.Path), c.GitHub.PrivateKey}
	read = slices.AppendSeq(read, maps.Values(c.References))
	read = slices.AppendSeq(read, maps.Values(c.Scratch.Tokens))

	for _, paths := range [][]string{write, read} {
		for i, p := range paths {
			if paths[i], err = filepath.Abs(p); err != nil {
				return nil, nil, err
			}
		}
		slices.Sort(paths)
	}
	return slices.Compact(write), slices.Compact(read), nil
}

func resolveConfigPath(configPath, p string) (string, error) {
	p = expandHome(p)
	if p == "" || filepath.IsAbs(p) {
		return p, nil
	}
	return filepath.Abs(filepath.Join(filepath.Dir(configPath), p))
}

// Keep both spellings so a key below state_dir is rejected even if it is
// itself a symlink, and a symlink elsewhere cannot point into state_dir.
func validateKeyLocation(stateDir, privateKey string) error {
	paths := func(p string) ([]string, error) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		// Resolve the original path so that a ".." after a symlink follows
		// the same directory as the eventual open.
		resolved, err := filepath.EvalSymlinks(p)
		if os.IsNotExist(err) {
			return []string{abs}, nil
		}
		if err != nil {
			return nil, err
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return nil, err
		}
		if resolved == abs {
			return []string{abs}, nil
		}
		return []string{abs, resolved}, nil
	}
	dirs, err := paths(stateDir)
	if err != nil {
		return fmt.Errorf("state_dir: %w", err)
	}
	keys, err := paths(privateKey)
	if err != nil {
		return fmt.Errorf("github.private_key: %w", err)
	}
	for _, dir := range dirs {
		for _, key := range keys {
			rel, err := filepath.Rel(dir, key)
			if err != nil {
				return err
			}
			if filepath.IsLocal(rel) {
				return fmt.Errorf("github.private_key must be outside state_dir")
			}
		}
	}
	return nil
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return p
}
