package window

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spreadissue"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

const windowSchema = `{"type":"object","additionalProperties":false,"required":["status","spread_answers","need"],"properties":{"status":{"type":"string","enum":["done","stopped"]},"spread_answers":` + roles.SpreadAnswersSchema + `,"need":` + answers.NeedSchema + `}}`

type windowResult struct {
	Status        string               `json:"status"`
	SpreadAnswers []roles.SpreadAnswer `json:"spread_answers"`
	Need          ledger.Need          `json:"need"`
}

func windowDraft(p *Review, a roles.SpreadAnswer) (issue.Draft, error) {
	var evidence strings.Builder
	fmt.Fprintf(&evidence, "Default-branch spread evidence at %s:", p.End)
	for _, citation := range a.Candidates {
		for i, c := range p.Selected {
			if ID(c.Key) != citation.Candidate {
				continue
			}
			fmt.Fprintf(&evidence, "\n- %+v: %d (denominator %d, thresholds %d/%d)", windowDisplayKey(c.Key), c.Count, c.Denominator, c.Threshold, c.CountThreshold)
			for _, id := range citation.Evidence {
				if site, ok := p.Evidence[i].WindowSites[id]; ok {
					fmt.Fprintf(&evidence, "\n  - commit %s, file %s", site.Commit, issue.QuoteSpread(site.Path))
					if site.Side != "" {
						fmt.Fprintf(&evidence, " (%s side)", site.Side)
					}
				} else {
					fmt.Fprintf(&evidence, "\n  - commit %s", p.Evidence[i].Sites[id])
				}
			}
		}
	}
	return spreadissue.Draft(a, issue.SpreadReviewKey(a, p.End), evidence.String())
}

// validateWindow does no filing. The result and rendered drafts are committed
// together before any write, including when recovering a completed raw result.
func validateWindow(p *Review, raw json.RawMessage) (windowResult, []issue.Draft, []string) {
	var result windowResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, nil, []string{err.Error()}
	}
	if result.Status == "stopped" {
		problems := answers.ValidateNeed(config.RoleArchitecture, result.Need)
		if len(result.SpreadAnswers) != 0 {
			problems = append(problems, "stopped must have empty spread_answers")
		}
		return result, nil, problems
	}
	if result.Status != "done" || result.Need.Kind != "" {
		return result, nil, []string{"done requires empty need"}
	}
	var drafts []issue.Draft
	problems := spread.ValidateAnswers(p.Evidence, result.SpreadAnswers, func(a roles.SpreadAnswer) error {
		d, err := windowDraft(p, a)
		if err == nil {
			drafts = append(drafts, d)
		}
		return err
	})
	return result, drafts, problems
}
