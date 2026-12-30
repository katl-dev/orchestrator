package hold

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestStatementKeepsEveryPart(t *testing.T) {
	long := func(c string) string { return strings.Repeat(c, 3000) + "end" + c }
	st := ledger.Statement{Summary: long("s"), Blocks: long("b"), Why: long("w"), Do: long("d"), Cause: ledger.CauseNeed, Category: "access"}
	body := renderStatement(st, ledger.Attempt{}, nil, 0, long("e"))
	for _, c := range []string{"s", "b", "w", "d", "e"} {
		if !strings.Contains(body, long(c)) {
			t.Errorf("part %q was cut", c)
		}
	}
}
