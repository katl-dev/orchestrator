package config

import (
	"errors"
	"maps"
	"slices"
)

// CheckReload refuses a configuration that differs from c in a setting fixed at
// startup: the repository, state directory, GitHub settings, issue status
// mapping and harnesses.
func (c *Config) CheckReload(next *Config) error {
	if next.Repo != c.Repo || next.StateDir != c.StateDir ||
		next.GitHub.AppID != c.GitHub.AppID || next.GitHub.PrivateKey != c.GitHub.PrivateKey ||
		next.IssueStatus != c.IssueStatus || !slices.Equal(next.GitHub.Trusted, c.GitHub.Trusted) || !maps.Equal(next.Harnesses, c.Harnesses) {
		return errors.New("repo, state_dir, github.app_id, github.private_key, github.trusted, issue_status and harnesses change only with a restart")
	}
	return nil
}
