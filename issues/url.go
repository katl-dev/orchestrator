package issues

import (
	"fmt"

	"github.com/katl-dev/orchestrator/internal/githubrepo"
)

// URL returns the GitHub link for an issue or pull request number.
func URL(repository string, number int) string {
	return fmt.Sprintf("https://%s/%s/issues/%d", githubrepo.Host, repository, number)
}
