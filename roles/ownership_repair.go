package roles

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review/pathclass"
)

const (
	maxRetirements      = 10
	maxRepairCallers    = 50
	maxLocalRepairPaths = 3
	consolidateRepair   = "consolidate"
	deferRepair         = "issue"
)

// OwnershipRepair describes the decision to keep, the sites to retire and the
// callers to rewire. Source and completion checks use the original literals.
type OwnershipRepair struct {
	Question      string             `json:"question"`
	OwnerPath     string             `json:"owner_path"`
	Definition    string             `json:"definition"`
	Retire        []RepairRetirement `json:"retire"`
	Callers       []RepairCaller     `json:"callers"`
	Preserve      string             `json:"preserve"`
	Compatibility string             `json:"compatibility"`
}

type RepairRetirement struct {
	Path    string `json:"path"`
	Literal string `json:"literal"`
}

type RepairCaller struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// Disposition returns the architecture decision for a validated repair. The
// caller classifies paths using the target's groups and excludes generated outputs.
func (r OwnershipRepair) Disposition(classify func(string) pathclass.Class) string {
	production := 0
	for path := range r.Paths() {
		if classify(path) == pathclass.Code {
			production++
		}
	}
	if production <= maxLocalRepairPaths {
		return consolidateRepair
	}
	return deferRepair
}

// Paths returns the distinct files the repair needs to edit.
func (r OwnershipRepair) Paths() map[string]bool {
	paths := map[string]bool{r.OwnerPath: true}
	for _, retirement := range r.Retire {
		paths[retirement.Path] = true
	}
	for _, caller := range r.Callers {
		paths[caller.Path] = true
	}
	return paths
}

// Local reports whether the repair fits in the author's change.
func (r OwnershipRepair) Local(classify func(string) pathclass.Class) bool {
	return r.Disposition(classify) == consolidateRepair
}

// Task renders the complete repair draft. The acceptance heading is the target's
// configured section name. The filing caller may attach a separate workflow.
func (r OwnershipRepair) Task(acceptanceHeading string) (title, body string, err error) {
	title, body, problems := r.task("repair", acceptanceHeading)
	if len(problems) != 0 {
		return "", "", &Invalid{Problems: problems}
	}
	return title, body, nil
}

func (r OwnershipRepair) task(path, acceptanceHeading string) (title, body string, problems []Problem) {
	problems = r.problems(path)
	if len(problems) != 0 {
		return "", "", problems
	}

	owner := field.CodeSpan(r.OwnerPath)
	definition := field.CodeSpan(r.Definition)
	retirements := make([]string, 0, len(r.Retire))
	for _, retirement := range r.Retire {
		retirements = append(retirements, field.CodeSpan(retirement.Literal)+" (source: "+field.CodeSpan(retirement.Path)+")")
	}
	callers := make([]string, 0, len(r.Callers))
	for _, caller := range r.Callers {
		callers = append(callers, field.CodeSpan(caller.Path)+" — "+field.CodeSpan(caller.Name))
	}
	retired, routes := strings.Join(retirements, ", "), strings.Join(callers, ", ")
	question := field.Neutralise(r.Question)
	prefix := fmt.Sprintf("Decision: %s\nOwner: %s — %s\nCallers: %s\nRetire: %s\nCompatibility: %s\nKeep other callers and feature changes out of scope.\n\n",
		question, owner, definition, routes, retired, field.Neutralise(r.Compatibility))
	body = prefix + fmt.Sprintf("**%s:** %s use %s. %s Searching production text finds %s once in %s and zero occurrences of each of %s.",
		acceptanceHeading, routes, owner, field.Neutralise(r.Preserve), definition, owner, retired)
	if _, err := field.NewProse(body, field.ProseCap); err != nil {
		return "", "", []Problem{{path, "rendered task body: " + err.Error()}}
	}
	if sectionPrefix, _, ok := issues.SectionWithPrefix(body, acceptanceHeading); !ok || sectionPrefix != prefix ||
		strings.TrimSpace(acceptanceHeading) == "" || strings.ContainsAny(acceptanceHeading, "\r\n") {
		return "", "", []Problem{{path, "rendered task requires the target's acceptance heading"}}
	}

	titleRunes := []rune("Unify " + question)
	title = strings.TrimSpace(string(titleRunes[:min(len(titleRunes), field.LineCap)]))
	return title, body, nil
}

func (r OwnershipRepair) problems(path string) []Problem {
	problems := ownershipLineProblems(path,
		ownershipLine{"question", r.Question}, ownershipLine{"definition", r.Definition},
		ownershipLine{"preserve", r.Preserve}, ownershipLine{"compatibility", r.Compatibility})
	problems = append(problems, repairPathProblems(path, "owner_path", r.OwnerPath)...)

	if len(r.Retire) < 1 || len(r.Retire) > maxRetirements {
		problems = append(problems, Problem{path + ".retire", fmt.Sprintf("must have between 1 and %d retirements", maxRetirements)})
	} else {
		seen := make(map[RepairRetirement]bool, len(r.Retire))
		for i, retirement := range r.Retire {
			site := fmt.Sprintf("%s.retire[%d]", path, i)
			problems = append(problems, repairPathProblems(site, "path", retirement.Path)...)
			problems = append(problems, ownershipLineProblems(site, ownershipLine{"literal", retirement.Literal})...)
			if retirement.Literal == r.Definition {
				problems = append(problems, Problem{site + ".literal", "must differ from the owner definition"})
			}
			if seen[retirement] {
				problems = append(problems, Problem{site, "must not repeat an earlier retirement"})
			}
			seen[retirement] = true
		}
	}

	if len(r.Callers) < 1 || len(r.Callers) > maxRepairCallers {
		problems = append(problems, Problem{path + ".callers", fmt.Sprintf("must have between 1 and %d callers", maxRepairCallers)})
	} else {
		seen := make(map[RepairCaller]bool, len(r.Callers))
		for i, caller := range r.Callers {
			site := fmt.Sprintf("%s.callers[%d]", path, i)
			problems = append(problems, repairPathProblems(site, "path", caller.Path)...)
			problems = append(problems, ownershipLineProblems(site, ownershipLine{"name", caller.Name})...)
			if seen[caller] {
				problems = append(problems, Problem{site, "must not repeat an earlier caller pair"})
			}
			seen[caller] = true
		}
	}
	return problems
}

func repairPathProblems(path, name, value string) []Problem {
	if problems := ownershipLineProblems(path, ownershipLine{name, value}); len(problems) != 0 {
		return problems
	}
	if message := plannedPathProblem(value); message != "" {
		return []Problem{{propertyPath(path, name), message}}
	}
	return nil
}
