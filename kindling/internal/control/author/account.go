package author

import (
	"os"
	"strings"

	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Read the author's location before running the configured fix commands.
// Only ordinary files inside the worktree contribute evidence.
func captureDecisionAccount(work string, groups []roles.DecisionGroup) spread.DecisionAccount {
	root, err := os.OpenRoot(work)
	if err == nil {
		defer func() { _ = root.Close() }()
	}
	files := map[string][]string{}
	return spread.CaptureAuthorAccount(groups, func(site roles.DecisionSite) string {
		if root == nil {
			return ""
		}
		lines, seen := files[site.Path]
		if !seen {
			if stat, err := root.Lstat(site.Path); err == nil && stat.Mode().IsRegular() {
				if data, err := root.ReadFile(site.Path); err == nil {
					lines = strings.Split(string(data), "\n")
				}
			}
			files[site.Path] = lines
		}
		if site.Line < 1 || site.Line > len(lines) {
			return ""
		}
		return lines[site.Line-1]
	})
}
