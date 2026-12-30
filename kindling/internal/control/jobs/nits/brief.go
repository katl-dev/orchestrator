package nits

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

func nitFileBound(patterns []string) string {
	if len(patterns) > 0 {
		return "the approved change or the implementer's configured paths"
	}
	return "the approved change"
}

func nitList(findings []issue.Finding) string {
	var b strings.Builder
	b.WriteString("## Listed nits\n\nLine numbers refer to the reviewed head.\n")
	for _, finding := range findings {
		if finding.Disposition != reviewpolicy.Nit {
			continue
		}
		fmt.Fprintf(&b, "\n### %s:%d\n\n%s\n", finding.Path, finding.Line, finding.Body)
		issue.WriteNitEdits(&b, finding.Edits)
	}
	return b.String()
}
