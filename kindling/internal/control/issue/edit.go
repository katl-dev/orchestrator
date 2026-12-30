package issue

import "github.com/katl-dev/orchestrator/kindling/internal/control/ledger"

type TemplateLineEdit struct {
	At      ledger.Location `json:"at"`
	Text    *string         `json:"text"`
	Replace []string        `json:"replace"`
}
