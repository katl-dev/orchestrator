package roles

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/review/pathclass"
)

const (
	maxOwners           = 10
	maxOwnerSection     = 1200
	maxOwnershipRepairs = 10
)

// OwnersHeading opens the section PlanSection renders.
const OwnersHeading = "## Decisions and owners"

// ChangeKind distinguishes a wholly mechanical change from one with decisions.
type ChangeKind string

const (
	MechanicalChange ChangeKind = "mechanical"
	BehaviourChange  ChangeKind = "behaviour"
)

// DecisionOwners is the ownership account shared by plans and author results.
type DecisionOwners struct {
	Change *ChangeKind `json:"change"`
	Owners []OwnerRow  `json:"owners"`
}

type OwnerRow struct {
	Question string `json:"question"`
	Owner    string `json:"owner"`
	Route    string `json:"route"`
	Agree    string `json:"agree"`
	Varies   string `json:"varies"`
}

// AuthorOwnership adds the repair evidence carried by a successful author result.
type AuthorOwnership struct {
	DecisionOwners
	Repairs []OwnershipRepair `json:"repairs"`
}

// MaxOwnershipRetirements is the retirement limit per repair.
const MaxOwnershipRetirements = maxRetirements

// MaxOwnershipRepairCallers is the caller limit per repair.
const MaxOwnershipRepairCallers = maxRepairCallers

// Validate checks the ownership fields for an outcome. Active means a plan or
// a successful code change for which a new account was requested.
func (a DecisionOwners) Validate(active bool) error {
	_, problems := a.section(active)
	if len(problems) != 0 {
		return &Invalid{Problems: problems}
	}
	return nil
}

// PlanSection renders the bounded section for an active account. Mechanical
// changes return an empty section. The caller includes it in the plan budget.
func (a DecisionOwners) PlanSection() (string, error) {
	section, problems := a.section(true)
	if len(problems) != 0 {
		return "", &Invalid{Problems: problems}
	}
	return section, nil
}

func (a DecisionOwners) section(active bool) (string, []Problem) {
	var problems []Problem
	if !active {
		if a.Change != nil {
			problems = append(problems, Problem{"change", "must be null for this outcome"})
		}
		if a.Owners != nil {
			problems = append(problems, Problem{"owners", "must be null for this outcome"})
		}
		return "", problems
	}
	if a.Change == nil {
		return "", []Problem{{"change", "must be non-null for a plan or successful code change"}}
	}
	switch *a.Change {
	case MechanicalChange:
		if a.Owners == nil || len(a.Owners) != 0 {
			problems = append(problems, Problem{"owners", "must be an empty array for a mechanical change"})
		}
		return "", problems
	case BehaviourChange:
		if len(a.Owners) < 1 || len(a.Owners) > maxOwners {
			return "", []Problem{{"owners", fmt.Sprintf("must have between 1 and %d rows for a behaviour change", maxOwners)}}
		}
	default:
		return "", []Problem{{"change", "must be mechanical or behaviour"}}
	}

	var section strings.Builder
	section.WriteString(OwnersHeading)
	questions := make(map[string]bool, len(a.Owners))
	for i, row := range a.Owners {
		path := fmt.Sprintf("owners[%d]", i)
		problems = append(problems, ownershipLineProblems(path,
			ownershipLine{"question", row.Question}, ownershipLine{"owner", row.Owner},
			ownershipLine{"route", row.Route}, ownershipLine{"agree", row.Agree}, ownershipLine{"varies", row.Varies})...)
		if questions[row.Question] {
			problems = append(problems, Problem{path + ".question", "group callers of the same question in one row"})
		}
		questions[row.Question] = true
		fmt.Fprintf(&section, "\n- %s Owner: %s. Route: %s. Agree: %s. May vary: %s.",
			field.Neutralise(row.Question), field.Neutralise(row.Owner), field.Neutralise(row.Route),
			field.Neutralise(row.Agree), field.Neutralise(row.Varies))
	}
	if utf8.RuneCountInString(section.String()) > maxOwnerSection {
		problems = append(problems, Problem{"owners", fmt.Sprintf("rendered section must be at most %d characters", maxOwnerSection)})
	}
	return section.String(), problems
}

// Validate also checks every repair against the task that filing would render.
func (a AuthorOwnership) Validate(active bool, acceptanceHeading string) error {
	_, problems := a.section(active)
	switch {
	case !active && a.Repairs != nil:
		problems = append(problems, Problem{"repairs", "must be null for this outcome"})
	case active && a.Repairs == nil:
		problems = append(problems, Problem{"repairs", "must be an array for a successful code change"})
	case len(a.Repairs) > maxOwnershipRepairs:
		problems = append(problems, Problem{"repairs", fmt.Sprintf("must have at most %d entries", maxOwnershipRepairs)})
	default:
		for i, repair := range a.Repairs {
			_, _, repairProblems := repair.task(fmt.Sprintf("repairs[%d]", i), acceptanceHeading)
			problems = append(problems, repairProblems...)
		}
	}
	if len(problems) != 0 {
		return &Invalid{Problems: problems}
	}
	return nil
}

// ReviewOwnership holds the architecture judgment fields needed to check its
// repair or agreement evidence. The caller checks citations against the tree.
type ReviewOwnership struct {
	Relation  string           `json:"relation"`
	Risk      string           `json:"risk"`
	Decision  string           `json:"decision"`
	Repair    *OwnershipRepair `json:"repair"`
	Agreement *Location        `json:"agreement"`
}

// Validate checks the evidence required by the judgment and whether the repair
// fits locally. The classifier uses the target's configured path groups.
func (r ReviewOwnership) Validate(acceptanceHeading string, classify func(string) pathclass.Class) error {
	var problems []Problem
	switch r.Relation {
	case "duplicate":
	case "similar":
		if r.Risk != "present" {
			problems = append(problems, Problem{"relation", "a similar instance requires present risk"})
		}
	default:
		problems = append(problems, Problem{"relation", "must be duplicate or similar"})
	}
	switch r.Risk {
	case "none", "latent", "present":
	default:
		problems = append(problems, Problem{"risk", "must be none, latent or present"})
	}
	if r.Decision == "leave" && r.Relation == "duplicate" {
		if r.Risk == "present" {
			problems = append(problems, Problem{"decision", "cannot leave a duplicate with present disagreement"})
		}
		if r.Agreement == nil {
			problems = append(problems, Problem{"agreement", "must cite the shared contract test"})
		} else if _, err := uncheckedLocation(r.Agreement.Path, r.Agreement.Line); err != nil {
			problems = append(problems, Problem{"agreement", err.Error()})
		}
	} else if r.Agreement != nil {
		problems = append(problems, Problem{"agreement", "must be null except for a duplicate left apart"})
	}
	switch r.Decision {
	case "leave":
		if r.Repair != nil {
			problems = append(problems, Problem{"repair", "must be null for leave"})
		}
	case consolidateRepair, deferRepair:
		if r.Repair == nil {
			problems = append(problems, Problem{"repair", "must describe the repair"})
			break
		}
		_, _, repairProblems := r.Repair.task("repair", acceptanceHeading)
		problems = append(problems, repairProblems...)
		if len(repairProblems) == 0 {
			if classify == nil {
				problems = append(problems, Problem{"repair", "path classification is required"})
			} else if want := r.Repair.Disposition(classify); r.Decision != want {
				problems = append(problems, Problem{"decision", "production path count requires " + want})
			}
		}
	default:
		problems = append(problems, Problem{"decision", "must be leave, consolidate or issue"})
	}
	if len(problems) != 0 {
		return &Invalid{Problems: problems}
	}
	return nil
}

type ownershipLine struct{ name, value string }

func ownershipLineProblems(path string, lines ...ownershipLine) []Problem {
	var problems []Problem
	for _, line := range lines {
		if _, err := field.NewLine(line.value, field.LineCap); err != nil {
			problems = append(problems, Problem{propertyPath(path, line.name), err.Error()})
		} else if strings.TrimSpace(line.value) == "" {
			problems = append(problems, Problem{propertyPath(path, line.name), "must not be blank"})
		}
	}
	return problems
}
