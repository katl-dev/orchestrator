package agent

import (
	_ "embed"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

//go:embed roles.toml
var committedRoles string

// Config contains model aliases, prices, families, role bindings and pools.
type Config struct {
	Models map[string]string // model IDs by "harness/alias"
	Prices map[string]Price  // prices by model ID
	// Families holds model families by model ID. A family belongs to the
	// model, not to the harness that drives it.
	Families map[string]string
	Roles    map[string][]Profile // profiles by role in escalation order
	Pools    map[string]Pool      // pools by name
}

// ProfilesForRole returns the configured profiles for an attempt's role.
func (c *Config) ProfilesForRole(role string) []Profile {
	if role == "designer-split" || role == "designer-closure" {
		role = "designer"
	}
	return c.Roles[role]
}

// Pool describes the limits of one harness account.
type Pool struct {
	Harness string
	Limits  []Limit
	Off     bool
}

// Limit describes a usage window for the whole account or a set of models.
type Limit struct {
	Window  string
	Scope   string
	Models  []string
	Length  time.Duration
	Anchor  time.Time
	Target  float64
	Paced   bool
	Dollars float64 // zero means no dollar limit is configured
}

// PoolFor returns the configured account for a harness, including when it is off.
func (c *Config) PoolFor(harness string) (name string, pool Pool, ok bool) {
	for name, pool := range c.Pools {
		if pool.Harness == harness {
			return name, pool, true
		}
	}
	return "", Pool{}, false
}

// Counts reports whether usage for the model contributes to this limit.
func (l Limit) Counts(modelID string) bool {
	return l.Scope == "" || (modelID != "" && slices.Contains(l.Models, modelID))
}

// LimitTokens sums attempt usage for each limit in configuration order.
func (p Pool) LimitTokens(usage []Usage) []Tokens {
	totals := make([]Tokens, len(p.Limits))
	for i, limit := range p.Limits {
		for _, u := range usage {
			if limit.Counts(u.ModelID) {
				totals[i] = totals[i].Add(u.Tokens)
			}
		}
	}
	return totals
}

// Price is the cost in dollars per million tokens of each kind.
type Price struct {
	Input      float64 `toml:"input"`
	Output     float64 `toml:"output"`
	CacheRead  float64 `toml:"cache_read"`
	CacheWrite float64 `toml:"cache_write"` // writes at standard retention
	// CacheWriteLong is the rate for writes at an extended retention.
	CacheWriteLong float64 `toml:"cache_write_long"`
}

type limitFile struct {
	Window string   `toml:"window"`
	Scope  string   `toml:"scope"`
	Models []string `toml:"models"`
	Length string   `toml:"length"`
	Anchor string   `toml:"anchor"`
	// Pointers distinguish omission from explicit zero values in each array entry.
	Target  *float64 `toml:"target"`
	Paced   *bool    `toml:"paced"`
	Dollars float64  `toml:"dollars"`
}

func (f limitFile) parse(modelIDs map[string]struct{}) (Limit, error) {
	switch f.Window {
	case "session", "weekly", "other":
	default:
		return Limit{}, fmt.Errorf("unknown window %q", f.Window)
	}

	length, err := time.ParseDuration(f.Length)
	if err != nil || length <= 0 {
		return Limit{}, fmt.Errorf("length %q must be a positive duration", f.Length)
	}
	anchor, err := time.Parse(time.RFC3339, f.Anchor)
	if err != nil {
		return Limit{}, fmt.Errorf("invalid anchor: %w", err)
	}

	if f.Scope == "" {
		if len(f.Models) > 0 {
			return Limit{}, fmt.Errorf("whole-account limit lists models")
		}
	} else {
		if len(f.Models) == 0 {
			return Limit{}, fmt.Errorf("scope %q has no models", f.Scope)
		}
		for _, id := range f.Models {
			if _, ok := modelIDs[id]; !ok {
				return Limit{}, fmt.Errorf("scope %q has unknown model ID %q", f.Scope, id)
			}
		}
	}

	limit := Limit{
		Window:  f.Window,
		Scope:   f.Scope,
		Models:  f.Models,
		Length:  length,
		Anchor:  anchor,
		Target:  90,
		Paced:   true,
		Dollars: f.Dollars,
	}
	if f.Target != nil {
		limit.Target = *f.Target
	}
	if f.Paced != nil {
		limit.Paced = *f.Paced
	}
	return limit, nil
}

// LoadConfig loads and validates the agent configuration at startup. The
// capabilities map contains the capabilities of each registered harness.
func LoadConfig(path string, capabilities map[string]Capabilities) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load agent configuration %q: %w", path, err)
	}
	return parseConfig(path, string(data), capabilities, true)
}

// CommittedConfig loads the role configuration embedded in the control plane.
// It skips harness registration and effort checks because the control plane
// holds no adapters. TestCommittedRoles validates the same file with them.
func CommittedConfig() (*Config, error) {
	return parseConfig("roles.toml", committedRoles, nil, false)
}

func parseConfig(path, data string, capabilities map[string]Capabilities, checkCapabilities bool) (*Config, error) {
	var file struct {
		Models   map[string]string `toml:"models"`
		Prices   map[string]Price  `toml:"prices"`
		Families map[string]string `toml:"families"`
		Roles    map[string]struct {
			Profiles []string `toml:"profiles"`
		} `toml:"roles"`
		Pools map[string]struct {
			Harness string      `toml:"harness"`
			Limits  []limitFile `toml:"limits"`
			Off     bool        `toml:"off"`
		} `toml:"pools"`
	}
	metadata, err := toml.Decode(data, &file)
	if err != nil {
		return nil, fmt.Errorf("load agent configuration %q: %w", path, err)
	}

	// An omitted rate is zero, which would price long writes at nothing.
	for _, id := range slices.Sorted(maps.Keys(file.Prices)) {
		if metadata.IsDefined("prices", id, "cache_write") && !metadata.IsDefined("prices", id, "cache_write_long") {
			return nil, fmt.Errorf("%s: model %q has cache_write and no cache_write_long", path, id)
		}
	}

	config := &Config{
		Models:   file.Models,
		Prices:   file.Prices,
		Families: file.Families,
		Roles:    make(map[string][]Profile, len(file.Roles)),
		Pools:    make(map[string]Pool, len(file.Pools)),
	}
	roles := slices.Sorted(maps.Keys(file.Roles))
	for _, role := range roles {
		binding := file.Roles[role]
		profiles := make([]Profile, 0, len(binding.Profiles))
		for _, text := range binding.Profiles {
			profile, err := ParseProfile(text)
			if err != nil {
				return nil, fmt.Errorf("%s: role %q: %w", path, role, err)
			}
			caps, ok := capabilities[profile.Harness]
			if checkCapabilities && !ok {
				return nil, fmt.Errorf("%s: role %q profile %q: unknown harness %q", path, role, text, profile.Harness)
			}
			alias := profile.ModelAlias()
			id := file.Models[alias]
			if strings.TrimSpace(id) == "" {
				return nil, fmt.Errorf("%s: role %q profile %q: model alias %q has no ID", path, role, text, alias)
			}
			if !metadata.IsDefined("prices", id, "input") &&
				!metadata.IsDefined("prices", id, "output") &&
				!metadata.IsDefined("prices", id, "cache_read") &&
				!metadata.IsDefined("prices", id, "cache_write") &&
				!metadata.IsDefined("prices", id, "cache_write_long") {
				return nil, fmt.Errorf("%s: role %q profile %q: model %q has no price", path, role, text, id)
			}
			if checkCapabilities && !slices.Contains(caps.Efforts, profile.Effort) {
				return nil, fmt.Errorf("%s: role %q profile %q: unsupported effort %q", path, role, text, profile.Effort)
			}
			family := file.Families[id]
			if strings.TrimSpace(family) == "" {
				return nil, fmt.Errorf("%s: role %q profile %q: model %q has no family", path, role, text, id)
			}
			profiles = append(profiles, profile)
		}
		config.Roles[role] = profiles
	}

	modelIDs := make(map[string]struct{}, len(file.Models))
	for _, id := range file.Models {
		if strings.TrimSpace(id) != "" {
			modelIDs[id] = struct{}{}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(file.Pools)) {
		entry := file.Pools[name]
		if other, _, ok := config.PoolFor(entry.Harness); ok {
			return nil, fmt.Errorf("%s: pools %q and %q both name harness %q", path, other, name, entry.Harness)
		}
		pool := Pool{Harness: entry.Harness, Off: entry.Off, Limits: make([]Limit, 0, len(entry.Limits))}
		hasWholeAccount := false
		for i, raw := range entry.Limits {
			limit, err := raw.parse(modelIDs)
			if err != nil {
				return nil, fmt.Errorf("%s: pool %q limit %d: %w", path, name, i+1, err)
			}
			hasWholeAccount = hasWholeAccount || limit.Scope == ""
			pool.Limits = append(pool.Limits, limit)
		}
		if !hasWholeAccount {
			return nil, fmt.Errorf("%s: pool %q has no whole-account limit", path, name)
		}
		config.Pools[name] = pool
	}
	for _, role := range roles {
		for _, profile := range config.Roles[role] {
			if _, _, ok := config.PoolFor(profile.Harness); !ok {
				return nil, fmt.Errorf("%s: role %q: harness %q has no pool", path, role, profile.Harness)
			}
		}
	}
	return config, nil
}
