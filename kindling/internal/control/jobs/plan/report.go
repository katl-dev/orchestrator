package plan

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Deliberate duplication: renderPlan in control's builders_test.go writes the
// same. Join them if those tests can seed plans by running the job.
func render(p issue.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling plan** by `%s`\n\n%s", p.Profile, issue.Neutralise(p.Text))
	return b.String()
}
