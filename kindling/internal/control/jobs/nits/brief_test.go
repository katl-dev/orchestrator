package nits

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Reject rewriting quoted text or losing the null that marks an insertion.
func TestNitBriefKeepsPlainText(t *testing.T) {
	at := ledger.Location{Path: "a.go", Line: 1}
	f := issue.Finding{Location: at, Disposition: reviewpolicy.Nit, Edits: []issue.TemplateLineEdit{{At: at, Replace: []string{"\t// a < b && b > c"}}}}
	list := nitBrief("head", []string{"a.go"}, []issue.Finding{f})
	if !strings.Contains(list, `"text":null,"replace":["\t// a < b && b > c"]`) {
		t.Fatalf("list = %q", list)
	}
}
