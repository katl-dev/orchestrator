package roles

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	ArchitectureRole  = "architecture"
	spreadAnswerGroup = "spread_answer"
)

// ArchitectureContext is the evidence actually shown in one architectural review.
type ArchitectureContext struct {
	Window     bool
	Duplicates bool // The brief includes separately admitted duplicate evidence.
	Candidates []SpreadEvidence
}

func (c *ArchitectureContext) Clone() *ArchitectureContext {
	if c == nil {
		return nil
	}
	copy := *c
	copy.Candidates = slices.Clone(c.Candidates)
	for i, candidate := range c.Candidates {
		copy.Candidates[i].Sites = maps.Clone(candidate.Sites)
		copy.Candidates[i].Matches = maps.Clone(candidate.Matches)
		copy.Candidates[i].WindowSites = maps.Clone(candidate.WindowSites)
	}
	return &copy
}

func (c *ArchitectureContext) Validate() error {
	if c == nil || len(c.Candidates) > MaxSpreadCandidates || c.Window && (len(c.Candidates) == 0 || c.Duplicates) {
		return errors.New("architecture review requires a bounded evidence context")
	}
	seen := make(map[string]bool, len(c.Candidates))
	for _, candidate := range c.Candidates {
		if candidate.ID == "" || seen[candidate.ID] {
			return errors.New("architecture context has an empty or repeated candidate identifier")
		}
		seen[candidate.ID] = true
		switch candidate.Measure {
		case "":
			if !c.Window && len(candidate.WindowSites) == 0 {
				continue
			}
		case SpreadWide, SpreadHot, SpreadTogether, SpreadTestMaintenance, SpreadUnitShare,
			SpreadUnitGrowth, SpreadSeparateGroups, SpreadCoupledUnits, SpreadGainSet:
			if c.Window {
				continue
			}
		}
		return errors.New("architecture candidate evidence does not match the review mode")
	}
	return nil
}

func spreadAnswerSchema(entry Entry) json.RawMessage {
	var schema map[string]json.RawMessage
	if err := json.Unmarshal([]byte(SpreadAnswersSchema), &schema); err != nil {
		panic(err)
	}
	schema["maxItems"], schema["minItems"] = schemaJSON(entry.List), schemaJSON(entry.Min)
	if entry.nullable() {
		schema["type"] = schemaJSON([]string{jsonArray, jsonNull})
	}
	schema["description"] = schemaJSON(entry.description())
	return schemaJSON(schema)
}

var spreadSchemaValidator = sync.OnceValue(func() *jsonschema.Resolved {
	var schema jsonschema.Schema
	if err := json.Unmarshal([]byte(SpreadAnswersSchema), &schema); err != nil {
		panic(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic(err)
	}
	return resolved
})

func validateSpreadShape(value any) error {
	// The schema validator sees json.Number as a string. Decode a JSON value
	// for the shape check and keep the original number for exact typed checks.
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return err
	}
	return spreadSchemaValidator().Validate(decoded)
}

func architectureProblems(doc document, c Context) []Problem {
	if err := c.Architecture.Validate(); err != nil {
		return []Problem{{"spread_answers", err.Error()}}
	}
	status, _ := doc["status"].(string)
	if status == "stopped" {
		if answers, ok := doc["spread_answers"].([]any); ok && len(answers) != 0 {
			return []Problem{{"spread_answers", "a stopped review requires an empty list"}}
		}
		return nil
	}
	if c.Architecture.Window && status != "done" || !c.Architecture.Window && status != "judged" {
		return []Problem{{"status", "use done for a window or judged for a head"}}
	}
	if instances, ok := doc["instances"].([]any); ok && len(instances) != 0 && !c.Architecture.Duplicates {
		return []Problem{{"instances", "duplicate judgments require separately admitted evidence"}}
	}
	raw, err := json.Marshal(doc["spread_answers"])
	if err != nil {
		return []Problem{{"spread_answers", "could not read the answers"}}
	}
	var answers []SpreadAnswer
	if err := json.Unmarshal(raw, &answers); err != nil {
		return []Problem{{"spread_answers", err.Error()}}
	}
	problems := ValidateSpreadAnswers(c.Architecture.Candidates, answers, func(a SpreadAnswer) error {
		_, _, err := c.Architecture.RenderCorrection(a, c.RequiredSection)
		return err
	})
	var result []Problem
	for _, problem := range problems {
		path, message, _ := strings.Cut(problem, ": ")
		result = append(result, Problem{path, message})
	}
	return result
}

// RenderCorrection builds the target intake text checked by the role validator.
// Only the pinned citation identities are needed to render the evidence.
func (c *ArchitectureContext) RenderCorrection(a SpreadAnswer, section string) (field.Line, field.Prose, error) {
	if a.Correction == nil {
		return field.Line{}, field.Prose{}, errors.New("missing spread correction")
	}
	correction := a.Correction
	var prefix strings.Builder
	prefix.WriteString("Measured change evidence")
	for _, citation := range a.Candidates {
		for _, candidate := range c.Candidates {
			if candidate.ID != citation.Candidate {
				continue
			}
			fmt.Fprintf(&prefix, "\n- %s", field.CodeSpan(candidate.ID))
			for _, id := range citation.Evidence {
				if site, ok := candidate.WindowSites[id]; ok {
					fmt.Fprintf(&prefix, "\n  - %s at %s", field.CodeSpan(site.Path), field.CodeSpan(site.Commit))
				} else if site, ok := candidate.Sites[id]; ok {
					fmt.Fprintf(&prefix, "\n  - %s", field.CodeSpan(site))
				}
			}
		}
	}
	fmt.Fprintf(&prefix, "\n\nObligation: %s\n\nNext edit: %s\n\nCost: %s\n\nReason: %s\n\n%s",
		a.Obligation, a.NextEdit, a.Cost, a.Reason, correction.Change)
	if correction.PlanningReason != "" {
		fmt.Fprintf(&prefix, "\n\nPlanning: %s", correction.PlanningReason)
	}
	before := field.Neutralise(prefix.String()) + "\n\n"
	body := before + fmt.Sprintf("**%s:** %s", section, field.Neutralise(correction.Acceptance))
	title, titleErr := field.NewLine(field.Neutralise(correction.Title), field.LineCap)
	prose, bodyErr := field.NewProse(body, field.ProseCap)
	actual, _, ok := issues.SectionWithPrefix(body, section)
	if strings.TrimSpace(section) == "" || strings.ContainsAny(section, "\r\n") || !ok || actual != before ||
		len(body) > field.ProseCap || titleErr != nil || bodyErr != nil {
		return field.Line{}, field.Prose{}, errors.New("rendered correction exceeds the draft bounds or lacks the target acceptance section")
	}
	return title, prose, nil
}
