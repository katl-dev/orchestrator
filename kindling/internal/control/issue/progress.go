package issue

import (
	"github.com/katl-dev/orchestrator/review/spread"
)

type RoundProgress struct {
	PreviousReport     string                  `json:"previous_report,omitempty"`
	LastReload         string                  `json:"last_reload,omitempty"`
	UsedReloads        int                     `json:"used_reloads,omitempty"`
	RepairedLegacyNeed bool                    `json:"repaired_legacy_need,omitempty"`
	PreviousRefused    bool                    `json:"previous_refused,omitempty"`
	Max                int                     `json:"max"`
	RefusalRound       bool                    `json:"refusal_round,omitempty"`
	ReloadLimit        int                     `json:"reload_limit,omitempty"`
	ReloadedResult     *string                 `json:"reloaded_result,omitempty"`
	DecisionAccount    *spread.DecisionAccount `json:"decision_account,omitempty"`
}
