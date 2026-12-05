package agent

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config contains model aliases, prices, families and role bindings validated by LoadConfig.
type Config struct {
	Models map[string]string // model IDs by "harness/alias"
	Prices map[string]Price  // prices by model ID
	// Families holds model families by model ID. A family belongs to the
	// model, not to the harness that drives it.
	Families map[string]string
	Roles    map[string][]Profile // profiles by role in escalation order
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

// LoadConfig loads and validates the agent configuration at startup. The
// capabilities map contains the capabilities of each registered harness.
func LoadConfig(path string, capabilities map[string]Capabilities) (*Config, error) {
	var file struct {
		Models   map[string]string `toml:"models"`
		Prices   map[string]Price  `toml:"prices"`
		Families map[string]string `toml:"families"`
		Roles    map[string]struct {
			Profiles []string `toml:"profiles"`
		} `toml:"roles"`
	}
	metadata, err := toml.DecodeFile(path, &file)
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
	}
	for _, role := range slices.Sorted(maps.Keys(file.Roles)) {
		binding := file.Roles[role]
		families := make([]string, 0, len(binding.Profiles))
		profiles := make([]Profile, 0, len(binding.Profiles))
		for _, text := range binding.Profiles {
			profile, err := ParseProfile(text)
			if err != nil {
				return nil, fmt.Errorf("%s: role %q: %w", path, role, err)
			}
			caps, ok := capabilities[profile.Harness]
			if !ok {
				return nil, fmt.Errorf("%s: role %q profile %q: unknown harness %q", path, role, text, profile.Harness)
			}
			alias := profile.Harness + "/" + profile.Model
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
			if !slices.Contains(caps.Efforts, profile.Effort) {
				return nil, fmt.Errorf("%s: role %q profile %q: unsupported effort %q", path, role, text, profile.Effort)
			}
			family := file.Families[id]
			if strings.TrimSpace(family) == "" {
				return nil, fmt.Errorf("%s: role %q profile %q: model %q has no family", path, role, text, id)
			}
			families = append(families, family)
			profiles = append(profiles, profile)
		}
		if err := CheckIndependence(role, families); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		config.Roles[role] = profiles
	}
	return config, nil
}
