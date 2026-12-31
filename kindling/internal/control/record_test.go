package control

import "github.com/katl-dev/orchestrator/kindling/internal/control/ledger"

func environmentNeed() ledger.Need {
	return ledger.Need{
		Kind:    ledger.NeedEnvironment,
		Summary: "Two commands are missing",
		What:    "Added them to the shell declaration.",
		Why:     "The turn needs the shell reloaded.",
		Tools:   []string{"bash", "kindling-test-tool"},
	}
}
