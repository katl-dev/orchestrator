package config

import "testing"

// Reject applying a setting that was read only at startup.
func TestCheckReload(t *testing.T) {
	for name, edit := range map[string]func(*Config){
		"repo":      func(c *Config) { c.Repo = "o/other" },
		"state_dir": func(c *Config) { c.StateDir = "/other" },
		"trusted":   func(c *Config) { c.GitHub.Trusted = []string{"b"} },
		"harnesses": func(c *Config) { c.Harnesses = map[string]Harness{"h": {}} },
	} {
		cur, next := &Config{}, &Config{}
		edit(next)
		if cur.CheckReload(next) == nil {
			t.Errorf("%s: change accepted", name)
		}
	}
	if err := (&Config{Slots: 1}).CheckReload(&Config{Slots: 2}); err != nil {
		t.Errorf("slots: %v", err)
	}
}
