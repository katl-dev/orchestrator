package hold

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Rejects a fence in a quoted diagnostic swallowing the release instructions.
func TestCeilingStatementAfterFencedDiagnostic(t *testing.T) {
	diagnostic := field.CodeBlock("unknown settings\n```\n## Build details")
	st := ledger.Statement{Summary: "s", Blocks: "Kindling's own update keeps failing:\n\n" + diagnostic, Why: "w", Do: "d", Category: ledger.CategoryInstallation}

	body := renderStatement(st, ledger.Attempt{}, nil, 0, "")

	var prose []string
	for line := range field.MarkdownLines(body) {
		if line.Fence == "" {
			prose = append(prose, line.Text)
		}
	}
	for _, prefix := range []string{"**Why the orchestrator cannot resolve it.**", "**What to do.**", "**Then** remove"} {
		if !slices.ContainsFunc(prose, func(line string) bool { return strings.HasPrefix(line, prefix) }) {
			t.Errorf("no unfenced line begins with %q:\n%s", prefix, body)
		}
	}
}
