package workitem

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

type resultSite = review.Site

func siteLocation(s resultSite) field.Location {
	at, _ := field.NewLocation(s.Path, s.Line, func(string) (int, bool) { return math.MaxInt, true })
	return at
}

func locations(sites []resultSite) []field.Location {
	var result []field.Location
	for _, site := range sites {
		result = append(result, siteLocation(site))
	}
	return result
}

// The template validator checks the typed text before conversion. Location
// identities are checked by readReviewer, since the controller has no checkout.
func line(s string) field.Line {
	v, _ := field.NewLine(s, field.LineCap)
	return v
}

func prose(s string) field.Prose {
	v, _ := field.NewProse(s, field.ProseCap)
	return v
}

func choice(s string) field.Choice {
	v, _ := field.NewChoice(s, []string{s})
	return v
}

type findingResult struct {
	review.FollowupFinding
	Disposition review.Disposition `json:"disposition,omitempty"`
	Origin      string             `json:"origin"`
	Trigger     string             `json:"trigger"`
	Consequence string             `json:"consequence"`
	OnMain      string             `json:"on_main"`
	Carries     *string            `json:"carries"`
	Edit        []struct {
		At      resultSite `json:"at"`
		Text    *string    `json:"text"`
		Replace []string   `json:"replace"`
	} `json:"edit"`
}

func (f findingResult) facts() review.Facts {
	return review.Facts{
		Question: review.Question(f.Question), Origin: review.Origin(f.Origin),
		Trigger: review.Trigger(f.Trigger), Consequence: review.Consequence(f.Consequence),
		HasEdit: len(f.Edit) > 0, Elsewhere: locations(f.Elsewhere),
	}
}

func (f findingResult) output(number int, d review.Decision) github.ReviewFinding {
	out := github.ReviewFinding{
		Number: number, At: siteLocation(f.At), Disposition: d.Disposition, Capped: d.Capped,
		Question: choice(f.Question), Origin: choice(f.Origin), Trigger: choice(f.Trigger),
		Consequence: choice(f.Consequence), Effect: prose(f.Effect), OnMain: prose(f.OnMain),
		Elsewhere: locations(f.Elsewhere), Evidence: prose(f.Evidence), Title: line(f.Title),
		DoneWhen: line(f.DoneWhen),
	}
	if f.Carries != nil {
		out.Carries = line(*f.Carries)
	}
	for _, edit := range f.Edit {
		e := github.ReviewLineEdit{At: siteLocation(edit.At)}
		if edit.Text != nil {
			e.Before = line(*edit.Text)
		}
		for _, replacement := range edit.Replace {
			e.Replace = append(e.Replace, line(replacement))
		}
		out.Edit = append(out.Edit, e)
	}
	return out
}

type reviewerResult struct {
	Summary      string
	Findings     []findingResult
	OpenDecision string `json:"open_decision"`
}

type checkerResult struct {
	Checks []struct {
		Finding, Holds, Reason, Origin, Trigger, Consequence string
		Confirmed                                            []resultSite
	}
}

func readReviewer(a controlplane.AttemptRecord) (reviewerResult, error) {
	var result reviewerResult
	if err := json.Unmarshal(a.Result, &result); err != nil {
		return result, &roles.Invalid{Problems: []roles.Problem{{Path: "findings", Message: "cannot decode finding locations"}}}
	}
	for i, finding := range result.Findings {
		sites := append([]resultSite{finding.At}, finding.Elsewhere...)
		for _, edit := range finding.Edit {
			sites = append(sites, edit.At)
		}
		for _, site := range sites {
			if siteLocation(site) == (field.Location{}) {
				return result, &roles.Invalid{Problems: []roles.Problem{{Path: fmt.Sprintf("findings[%d]", i), Message: "invalid location"}}}
			}
		}
	}
	return result, nil
}

func resultContext(earlier Review, previous, current reviewerResult) roles.Context {
	c := roles.Context{LaterRound: earlier.Generation != 0, EarlierFindings: len(previous.Findings)}
	for _, f := range current.Findings {
		c.Elsewhere = append(c.Elsewhere, locations(f.Elsewhere))
	}
	return c
}

func leaseContext(c roles.Context) *controlplane.ResultContext {
	return &controlplane.ResultContext{LaterRound: c.LaterRound, EarlierFindings: c.EarlierFindings, Elsewhere: c.Elsewhere}
}

func validateReviewResult(a controlplane.AttemptRecord, c roles.Context) error {
	t, err := roles.Load(a.Role)
	if err != nil {
		return err
	}
	return t.Validate(a.Result, c)
}

func judgedOutput(rv Review, found reviewerResult, checked checkerResult) github.ReviewOutput {
	output := github.ReviewOutput{Verdict: rv.Verdict, Risky: rv.Risky, Summary: prose(found.Summary), OpenDecision: prose(found.OpenDecision)}
	for _, c := range checked.Checks {
		n, _ := strconv.Atoi(c.Finding)
		f := found.Findings[n-1]
		if c.Holds == "no" {
			output.Dropped = append(output.Dropped, github.DroppedFinding{Number: n, At: siteLocation(f.At), Reason: line(c.Reason)})
			continue
		}
		f.Origin, f.Trigger, f.Consequence, f.Elsewhere = c.Origin, c.Trigger, c.Consequence, c.Confirmed
		output.Findings = append(output.Findings, f.output(n, rv.Decisions[n-1]))
	}
	return output
}

func findingBrief(found reviewerResult) string {
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	// The brief carries exact model-facing locations and edit text.
	encoder.SetEscapeHTML(false)
	for i, f := range found.Findings {
		fmt.Fprintf(&text, "\nFinding %d: ", i+1)
		_ = encoder.Encode(f)
	}
	return text.String()
}

func reviewFindingsBrief(earlier Review, previous, current reviewerResult) string {
	var text strings.Builder
	if earlier.Generation != 0 {
		fmt.Fprintf(&text, "\n## Earlier verified review findings at %s\n%s", earlier.Head, findingBrief(previous))
	}
	if len(current.Findings) > 0 {
		fmt.Fprintf(&text, "\n## Current review findings\n%s", findingBrief(current))
	}
	return text.String()
}

func invalidReview(message string) *roles.Invalid {
	return &roles.Invalid{Problems: []roles.Problem{{Path: "review", Message: message}}}
}

func readChecker(a controlplane.AttemptRecord, findings int) (checkerResult, error) {
	var result checkerResult
	if err := json.Unmarshal(a.Result, &result); err != nil {
		return result, invalidReview("cannot decode checker result")
	}
	for _, check := range result.Checks {
		n, err := strconv.Atoi(check.Finding)
		if err != nil || n < 1 || n > findings {
			return result, invalidReview("checker finding number out of range")
		}
	}
	return result, nil
}
