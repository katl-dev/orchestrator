package plan

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func render(p issue.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling plan** by `%s`\n\n%s", p.Profile, issue.Neutralise(p.Text))
	return b.String()
}
