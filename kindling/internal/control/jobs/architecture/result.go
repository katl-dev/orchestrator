package architecture

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// Schema is the schema of the architectural review's result.
var Schema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "more", "summary", "instances", "spread_answers"],
  "properties": {
    "status": {"type": "string", "enum": ["judged", "more"]},
    "spread_answers": `+roles.SpreadAnswersSchema+`,
    "more": {"type": "string"},
    "summary": {"type": "string"},
    "instances": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["what", "added", "existing", "relation", "risk", "divergence", "cost", "decision", "reason", "revisit"],
        "properties": {
          "what": {"type": "string"},
          "added": LOCATION_ITEM,
          "existing": {"type": "array", "items": LOCATION_ITEM},
          "relation": {"type": "string", "enum": ["duplicate", "similar"]},
          "risk": {"type": "string", "enum": ["none", "latent", "present"]},
          "divergence": {"type": "string"},
          "cost": {"type": "string"},
          "decision": {"type": "string", "enum": ["leave", "consolidate", "issue"]},
          "reason": {"type": "string"},
          "revisit": {"type": "string"}
        }
      }
    }
  }
}`, "LOCATION_ITEM", answers.LocationSchema))

// Deliberate duplication: archResult in control's builders_test.go encodes the
// same. Join them if this type is exported.
type result struct {
	Status        string               `json:"status"`
	More          string               `json:"more"`
	Summary       string               `json:"summary"`
	Instances     []ledger.Instance    `json:"instances"`
	SpreadAnswers []roles.SpreadAnswer `json:"spread_answers"`
}

type instanceCheck struct {
	lines        map[string]int
	added        map[string]map[int]bool
	since        map[string]map[int]bool
	earlier      []ledger.Instance
	judgedOnHead []ledger.Instance
	sites        []issue.Range
	moreAllowed  bool
}

func validateInstances(v instanceCheck, res result) []string {
	switch res.Status {
	case ledger.OutcomeMore:
		if !v.moreAllowed {
			return []string{"status: use judged because this head already had a wider search"}
		}
		if !answers.SingleLine(res.More) {
			return []string{"more: give one line naming what the scout should look for"}
		}
		return nil
	case "judged":
	default:
		return []string{"status: use judged or more"}
	}
	if len(res.Instances) > 10 {
		return []string{"instances: report at most ten"}
	}

	var problems []string
	for i, in := range res.Instances {
		field := fmt.Sprintf("instances[%d]", i)
		repeatsConsolidation := func(old ledger.Instance) bool {
			return in.Decision == ledger.DecisionConsolidate && old.Decision == ledger.DecisionConsolidate && old.Added.Path == in.Added.Path
		}
		if !answers.ValidLocation(in.Added, v.lines) || !v.added[in.Added.Path][in.Added.Line] {
			problems = append(problems, field+".added: cite an added line in the head")
		}
		if len(in.Existing) < 1 || len(in.Existing) > 5 {
			problems = append(problems, field+".existing: cite one to five existing locations")
		}
		for j, at := range in.Existing {
			reported := slices.ContainsFunc(v.sites, func(r issue.Range) bool {
				return r.Path == at.Path && at.Line >= r.Line && at.Line-r.Line < r.Lines
			})
			earlier := slices.ContainsFunc(v.earlier, func(old ledger.Instance) bool {
				return repeatsConsolidation(old) && slices.Contains(old.Existing, at)
			})
			if !answers.ValidLocation(at, v.lines) || !reported && !earlier {
				problems = append(problems, fmt.Sprintf("%s.existing[%d]: cite a line within a reported site or use the current location listed for the consolidation you are repeating", field, j))
			}
		}
		if !answers.SingleLine(in.What) || strings.TrimSpace(in.Divergence) == "" || strings.TrimSpace(in.Cost) == "" {
			problems = append(problems, field+": name the responsibility, the concrete divergence and the cost")
		}
		if in.Relation != "duplicate" && in.Relation != "similar" {
			problems = append(problems, field+".relation: use duplicate or similar")
		}
		if in.Risk != "none" && in.Risk != "latent" && in.Risk != "present" {
			problems = append(problems, field+".risk: use none, latent or present")
		}
		if in.Reason != "" && !answers.SingleLine(in.Reason) {
			problems = append(problems, field+".reason: use one line")
		}
		switch in.Decision {
		case ledger.DecisionLeave:
			if !answers.SingleLine(in.Revisit) || in.Risk == "present" && !answers.SingleLine(in.Reason) {
				problems = append(problems, field+": leave needs a revisit condition and a reason when the risk is present")
			}
		case ledger.DecisionConsolidate, ledger.DecisionIssue:
			if in.Risk == "none" {
				problems = append(problems, field+".decision: consolidation requires latent or present risk")
			}
		default:
			problems = append(problems, field+".decision: use leave, consolidate or issue")
		}
		if slices.ContainsFunc(v.judgedOnHead, func(old ledger.Instance) bool {
			return old.Added == in.Added && (old.Decision != ledger.DecisionConsolidate || in.Decision != ledger.DecisionConsolidate)
		}) {
			problems = append(problems, field+".added: this location already has an architectural decision on this head")
		}
		if v.since != nil && !v.since[in.Added.Path][in.Added.Line] && !slices.ContainsFunc(v.earlier, repeatsConsolidation) {
			problems = append(problems, field+".added: omit an entry whose earlier decision still stands. For a new instance, cite the changed responsibility on a line added since the earlier judgment. Repeat a consolidation on the same path only if it still needs to be carried out. If no entries remain, return `status: judged` with `instances: []`.")
		}
	}
	return problems
}
