package issue

import "github.com/katl-dev/orchestrator/kindling/internal/control/ledger"

// StatementCategories are what a maintainer can be asked for.
var StatementCategories = []string{"access", "spend", ledger.CategoryRequirement, "outside", ledger.CategoryInstallation}
