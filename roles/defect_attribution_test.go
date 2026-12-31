package roles_test

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

func TestDefectAttributionExample(t *testing.T) {
	for _, name := range []string{"triager", "diagnoser"} {
		t.Run(name, func(t *testing.T) {
			role, err := roles.Load(name)
			if err != nil {
				t.Fatal(err)
			}
			for line := range strings.SplitSeq(role.Body, "\n") {
				if strings.HasPrefix(line, "**Introduced by:") {
					if got := issues.IntroducedBy(line); got != 123 {
						t.Errorf("defect attribution example %q parsed as #%d, want #123", line, got)
					}
					return
				}
			}
			t.Fatal("missing defect attribution example")
		})
	}
}
