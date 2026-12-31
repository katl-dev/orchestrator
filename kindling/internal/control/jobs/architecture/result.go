package architecture

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/pathclass"
	"github.com/katl-dev/orchestrator/roles"
)

// Schema is the schema of the architectural review's result.
var Schema = json.RawMessage(strings.NewReplacer("LOCATION_ITEM", answers.LocationSchema, "REPAIR_ITEM", answers.OwnershipRepairSchema).Replace(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "more", "summary", "instances", "spread_answers"],
  "properties": {
    "status": {"type": "string", "enum": ["judged", "more"]},
    "spread_answers": ` + roles.SpreadAnswersSchema + `,
    "more": {"type": "string"},
    "summary": {"type": "string"},
    "instances": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["what", "added", "existing", "relation", "risk", "divergence", "cost", "decision", "reason", "revisit", "repair", "agreement"],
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
          "revisit": {"type": "string"},
          "repair": {"anyOf": [REPAIR_ITEM, {"type": "null"}]},
          "agreement": {"anyOf": [LOCATION_ITEM, {"type": "null"}]}
        }
      }
    }
  }
}`))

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
	classify     func(string) pathclass.Class
	contents     map[string][]string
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
		if len(res.Instances) > 0 {
			return []string{"instances: use an empty array when asking for a wider search"}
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
		if !answers.SingleLine(in.Reason) {
			problems = append(problems, field+".reason: explain the decision in one line")
		}
		if in.Decision == ledger.DecisionLeave && !answers.SingleLine(in.Revisit) {
			problems = append(problems, field+".revisit: leave needs a revisit condition")
		}
		problems = append(problems, v.ownershipProblems(field, in)...)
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

func (v instanceCheck) ownershipProblems(field string, in ledger.Instance) []string {
	judgment := roles.ReviewOwnership{
		Relation: in.Relation,
		Risk:     in.Risk,
		Decision: in.Decision,
		Repair:   in.Repair,
	}
	if at := in.Agreement; at != nil {
		judgment.Agreement = &roles.Location{Path: at.Path, Line: at.Line}
	}
	if err := judgment.Validate(issue.DoneWhenName, v.classify); err != nil {
		var problems []string
		for _, problem := range answers.Problems(err) {
			problems = append(problems, field+"."+problem)
		}
		return problems
	}

	if at := in.Agreement; at != nil {
		if !answers.ValidLocation(*at, v.lines) || v.classify(at.Path) != pathclass.Tests ||
			strings.TrimSpace(v.contents[at.Path][at.Line-1]) == "" {
			return []string{field + ".agreement: cite a nonblank line of the shared test in a configured test path at the judged head"}
		}
	}
	var problems []string
	if repair := in.Repair; repair != nil {
		for i, retirement := range repair.Retire {
			if !slices.ContainsFunc(v.contents[retirement.Path], func(line string) bool {
				return strings.Contains(line, retirement.Literal)
			}) {
				problems = append(problems, fmt.Sprintf("%s.repair.retire[%d]: %q does not hold %q at the judged head", field, i, retirement.Path, retirement.Literal))
			}
		}
		for i, caller := range repair.Callers {
			if _, found := v.contents[caller.Path]; !found {
				problems = append(problems, fmt.Sprintf("%s.repair.callers[%d]: %q does not exist at the judged head", field, i, caller.Path))
			}
		}
	}
	return problems
}
