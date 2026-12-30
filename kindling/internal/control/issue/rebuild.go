package issue

import "strings"

// IndentedRebuild sets the maintainer's rebuild steps off as a Markdown code
// block, or returns "" when there are none.
func IndentedRebuild(steps string) string {
	if steps == "" {
		return ""
	}
	return "\n    " + strings.ReplaceAll(steps, "\n", "\n    ")
}
