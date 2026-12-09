package issues

import "fmt"

// URL returns the GitHub link for an issue or pull request number.
func URL(repository string, number int) string {
	return fmt.Sprintf("https://github.com/%s/issues/%d", repository, number)
}
