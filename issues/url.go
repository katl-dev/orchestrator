package issues

import "fmt"

const githubHost = "github.com"

// URL returns the GitHub link for an issue or pull request number.
func URL(repository string, number int) string {
	return fmt.Sprintf("https://%s/%s/issues/%d", githubHost, repository, number)
}
