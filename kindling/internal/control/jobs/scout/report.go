package scout

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func render(report issue.ScoutReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Scout report on %s\n\nSearched: %s\n\n%d candidates\n", issue.ShortSHA(report.Head), strings.Join(report.Searched, ", "), len(report.Candidates))
	for _, c := range report.Candidates {
		fmt.Fprintf(&b, "\n- %s:%d (%d lines) — %s\n", c.Added.Path, c.Added.Line, c.Added.Lines, c.Does)
		for _, site := range c.Sites {
			fmt.Fprintf(&b, "  - %s:%d (%d lines) — %s. Used by %s. Difference: %s\n", site.At.Path, site.At.Line, site.At.Lines, site.Does, site.Used, site.Differs)
			if len(site.Callers) > 0 {
				fmt.Fprintf(&b, "    Callers: %s\n", issue.Locations(site.Callers))
			}
		}
		if len(c.Designs) > 0 {
			fmt.Fprintf(&b, "  Designs: %s\n", issue.Locations(c.Designs))
		}
	}
	return issue.Neutralise(b.String())
}
