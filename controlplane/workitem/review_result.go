package workitem

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type resultSite struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

func (s resultSite) location() (field.Location, error) {
	// The runner has already checked the result against the checkout.
	return field.NewLocation(s.Path, s.Line, func(string) (int, bool) { return math.MaxInt, true })
}

type findingResult struct {
	At          resultSite   `json:"at"`
	Question    string       `json:"question"`
	Origin      string       `json:"origin"`
	Trigger     string       `json:"trigger"`
	Consequence string       `json:"consequence"`
	Effect      string       `json:"effect"`
	OnMain      string       `json:"on_main"`
	Elsewhere   []resultSite `json:"elsewhere"`
	Evidence    string       `json:"evidence"`
	Edit        []struct {
		At      resultSite `json:"at"`
		Text    *string    `json:"text"`
		Replace []string   `json:"replace"`
	} `json:"edit"`
	Title       string             `json:"title"`
	DoneWhen    string             `json:"done_when"`
	Carries     *string            `json:"carries"`
	Disposition review.Disposition `json:"disposition,omitempty"`
}

type reviewerResult struct {
	Findings []findingResult `json:"findings"`
}

func readReviewer(a controlplane.AttemptRecord) (reviewerResult, error) {
	var result reviewerResult
	if err := json.Unmarshal(a.Result, &result); err != nil {
		return result, fmt.Errorf("decode reviewer result: %w", err)
	}
	for i, finding := range result.Findings {
		sites := append([]resultSite{finding.At}, finding.Elsewhere...)
		for _, edit := range finding.Edit {
			sites = append(sites, edit.At)
		}
		for _, site := range sites {
			if _, err := site.location(); err != nil {
				return result, fmt.Errorf("finding %d: %w", i+1, err)
			}
		}
	}
	return result, nil
}

type checkedFinding struct {
	Finding, Origin, Trigger, Consequence string
	Confirmed                             []resultSite
}

func readReviewChecks(a controlplane.AttemptRecord, findings int) ([]checkedFinding, error) {
	var result struct{ Checks []checkedFinding }
	if err := json.Unmarshal(a.Result, &result); err != nil {
		return nil, fmt.Errorf("decode checker result: %w", err)
	}
	if len(result.Checks) != findings {
		return nil, fmt.Errorf("checker result has %d checks for %d findings", len(result.Checks), findings)
	}
	ordered := make([]checkedFinding, findings)
	for _, check := range result.Checks {
		n, err := strconv.Atoi(check.Finding)
		if err != nil || n < 1 || n > findings || ordered[n-1].Finding != "" {
			return nil, fmt.Errorf("checker result has invalid finding number %q", check.Finding)
		}
		ordered[n-1] = check
	}
	return ordered, nil
}

func earlierReview(f Facts) (Review, []findingResult, error) {
	var earlier Review
	var reviewed controlplane.AttemptRecord
	plan := latestPlan(f.Plans).Generation
	for _, rv := range f.Reviews {
		if rv.Generation <= max(plan, earlier.Generation) || rv.Head == f.PR.Head {
			continue
		}
		i := slices.IndexFunc(f.Attempts, func(a controlplane.AttemptRecord) bool {
			return isReviewerRole(a.Role) && a.Generation == rv.Generation && a.BriefPR == f.PR.Number
		})
		if i >= 0 {
			earlier, reviewed = rv, f.Attempts[i]
		}
	}
	if earlier.Generation == 0 {
		return earlier, nil, nil
	}
	found, err := readReviewer(reviewed)
	if err != nil {
		return earlier, nil, err
	}
	if len(earlier.Dispositions) != len(found.Findings) {
		return earlier, nil, fmt.Errorf("earlier review has %d dispositions for %d findings", len(earlier.Dispositions), len(found.Findings))
	}
	if len(found.Findings) == 0 {
		return earlier, nil, nil
	}
	var checks []checkedFinding
	for _, a := range slices.Backward(f.Attempts) {
		if a.Role == checker && a.ReviewAttempt == reviewed.ID && a.Outcome == measures.OutcomeDone && a.EnvironmentError == "" {
			checks, err = readReviewChecks(a, len(found.Findings))
			if err != nil {
				return earlier, nil, err
			}
			break
		}
	}
	if checks == nil {
		return earlier, nil, fmt.Errorf("earlier review %s is missing its checker result", reviewed.ID)
	}
	var verified []findingResult
	for i, disposition := range earlier.Dispositions {
		if disposition == "" {
			continue
		}
		finding, check := found.Findings[i], checks[i]
		finding.Disposition = disposition
		finding.Origin, finding.Trigger, finding.Consequence = check.Origin, check.Trigger, check.Consequence
		finding.Elsewhere = check.Confirmed
		verified = append(verified, finding)
	}
	return earlier, verified, nil
}

func reviewResultContext(role string, earlier Review, previous []findingResult, current reviewerResult) *controlplane.ResultContext {
	if role != checker {
		return &controlplane.ResultContext{LaterRound: earlier.Generation != 0, EarlierFindings: len(previous)}
	}
	c := &controlplane.ResultContext{Elsewhere: make([][]field.Location, len(current.Findings))}
	for i, finding := range current.Findings {
		for _, site := range finding.Elsewhere {
			location, _ := site.location() // readReviewer has checked every site.
			c.Elsewhere[i] = append(c.Elsewhere[i], location)
		}
	}
	return c
}

func reviewFindingsBrief(earlier Review, previous []findingResult, current reviewerResult) string {
	var brief, encoded strings.Builder
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	appendFindings := func(findings []findingResult) {
		for i, finding := range findings {
			encoded.Reset()
			_ = encoder.Encode(finding) // The finding consists only of JSON values.
			fmt.Fprintf(&brief, "\nFinding %d\n\n%s\n", i+1, field.CodeBlock(strings.TrimSuffix(encoded.String(), "\n")))
		}
	}
	if earlier.Generation != 0 {
		fmt.Fprintf(&brief, "\n## Earlier verified review findings at %s\n", earlier.Head)
		appendFindings(previous)
	}
	if len(current.Findings) != 0 {
		brief.WriteString("\n## Current review findings\n")
		appendFindings(current.Findings)
	}
	return brief.String()
}
