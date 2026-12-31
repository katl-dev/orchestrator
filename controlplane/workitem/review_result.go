package workitem

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/target"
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
	Summary      string          `json:"summary"`
	OpenDecision string          `json:"open_decision"`
	Findings     []findingResult `json:"findings"`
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
	Finding, Holds, Reason, Origin, Trigger, Consequence string
	Duplicate, Group                                     string
	Confirmed                                            []resultSite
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

func earlierReview(f Facts, role string) (Review, []findingResult, error) {
	var earlier Review
	plan := latestPlan(f.Plans).Generation
	for _, rv := range f.Reviews {
		// Code and spike reviews judge different criteria. Start a fresh
		// round across that boundary so earlier findings cannot cap it.
		if rv.Spike == (role == spikeReviewer) && rv.PR == f.PR.Number &&
			rv.Generation > max(plan, earlier.Generation) && rv.Head != f.PR.Head {
			earlier = rv
		}
	}
	verified, err := verifiedReviewFindings(earlier, f.Attempts)
	return earlier, verified, err
}

func reviewAttempt(attempts []controlplane.AttemptRecord, id string) (controlplane.AttemptRecord, bool) {
	i := slices.IndexFunc(attempts, func(a controlplane.AttemptRecord) bool { return a.ID == id })
	if i < 0 {
		return controlplane.AttemptRecord{}, false
	}
	return attempts[i], true
}

func recordedReviewResults(rv Review, attempts []controlplane.AttemptRecord) (reviewerResult, []checkedFinding, error) {
	finder, ok := reviewAttempt(attempts, rv.Reviewer)
	if !ok {
		return reviewerResult{}, nil, fmt.Errorf("review %d is missing reviewer %q", rv.Generation, rv.Reviewer)
	}
	found, err := readReviewer(finder)
	if err != nil {
		return found, nil, err
	}
	if len(rv.Dispositions) != len(found.Findings) {
		return found, nil, fmt.Errorf("review %d has %d dispositions for %d findings", rv.Generation, len(rv.Dispositions), len(found.Findings))
	}
	if rv.Checker == "" && len(found.Findings) == 0 {
		return found, nil, nil
	}
	check, ok := reviewAttempt(attempts, rv.Checker)
	if !ok {
		return found, nil, fmt.Errorf("review %d is missing checker %q", rv.Generation, rv.Checker)
	}
	checks, err := readReviewChecks(check, len(found.Findings))
	return found, checks, err
}

func verifiedReviewFindings(rv Review, attempts []controlplane.AttemptRecord) ([]findingResult, error) {
	if rv.Reviewer == "" {
		return nil, nil
	}
	found, checks, err := recordedReviewResults(rv, attempts)
	if err != nil {
		return nil, err
	}
	return verifiedFindings(rv, found, checks), nil
}

func verifiedFindings(rv Review, found reviewerResult, checks []checkedFinding) []findingResult {
	var verified []findingResult
	for i, disposition := range rv.Dispositions {
		if disposition != "" {
			verified = append(verified, found.Findings[i].verified(checks[i], disposition))
		}
	}
	return verified
}

func (f findingResult) verified(check checkedFinding, disposition review.Disposition) findingResult {
	f.Disposition = disposition
	f.Origin, f.Trigger, f.Consequence = check.Origin, check.Trigger, check.Consequence
	f.Elsewhere = check.Confirmed
	return f
}

func siteLocations(sites []resultSite) []field.Location {
	var locations []field.Location
	for _, site := range sites {
		at, _ := site.location() // Result validation checks location identities before conversion.
		locations = append(locations, at)
	}
	return locations
}

func (f findingResult) facts() review.Facts {
	return f.reportedFacts().facts()
}

func (f findingResult) reportedFacts() reportedFindingFacts {
	return reportedFindingFacts{
		Question:    review.Question(f.Question),
		Origin:      review.Origin(f.Origin),
		Trigger:     review.Trigger(f.Trigger),
		Consequence: review.Consequence(f.Consequence),
		HasEdit:     len(f.Edit) > 0,
		Elsewhere:   f.Elsewhere,
	}
}

func (reported reportedFindingFacts) facts() review.Facts {
	return review.Facts{
		Question:    reported.Question,
		Origin:      reported.Origin,
		Trigger:     reported.Trigger,
		Consequence: reported.Consequence,
		Elsewhere:   siteLocations(reported.Elsewhere),
	}
}

func reviewLine(s string) field.Line {
	v, _ := field.NewLine(s, field.LineCap)
	return v
}

func reviewProse(s string) field.Prose {
	v, _ := field.NewProse(s, field.ProseCap)
	return v
}

func reviewChoice(s string) field.Choice {
	v, _ := field.NewChoice(s, []string{s})
	return v
}

func (f findingResult) output(at field.Location, capped bool) github.ReviewFinding {
	out := github.ReviewFinding{
		At:          at,
		Disposition: f.Disposition,
		Capped:      capped,
		Question:    reviewChoice(f.Question),
		Origin:      reviewChoice(f.Origin),
		Trigger:     reviewChoice(f.Trigger),
		Consequence: reviewChoice(f.Consequence),
		Effect:      reviewProse(f.Effect),
		OnMain:      reviewProse(f.OnMain),
		Elsewhere:   siteLocations(f.Elsewhere),
		Evidence:    reviewProse(f.Evidence),
		Title:       reviewLine(f.Title),
		DoneWhen:    reviewLine(f.DoneWhen),
	}
	if f.Carries != nil {
		out.Carries = reviewLine(*f.Carries)
	}
	for _, edit := range f.Edit {
		location, _ := edit.At.location()
		e := github.ReviewLineEdit{At: location}
		if edit.Text != nil {
			before, _ := field.NewEditLine(*edit.Text, field.ProseCap)
			e.Before = &before
		}
		for _, replacement := range edit.Replace {
			line, _ := field.NewEditLine(replacement, field.ProseCap)
			e.Replace = append(e.Replace, line)
		}
		out.Edit = append(out.Edit, e)
	}
	return out
}

func reviewOutput(cfg target.Config, rv Review, found reviewerResult, checks []checkedFinding, authorKeys []string) github.ReviewOutput {
	output := github.ReviewOutput{
		Verdict:      rv.Verdict,
		Risky:        rv.Risky,
		Summary:      reviewProse(found.Summary),
		OpenDecision: reviewProse(found.OpenDecision),
	}
	planned, duplicates := planReviewFollowups(cfg, rv, found, checks, authorKeys)
	for _, issue := range planned {
		for i, number := range issue.members {
			output.FollowUps = append(output.FollowUps, github.ReviewFollowUp{
				Finding:   number,
				With:      slices.Concat(issue.members[:i], issue.members[i+1:]),
				SplitFrom: issue.splitFrom,
			})
		}
	}
	for number, duplicate := range duplicates {
		output.FollowUps = append(output.FollowUps, github.ReviewFollowUp{
			Finding:        number,
			Duplicate:      duplicate.Finding,
			DuplicateIssue: duplicate.Issue,
			DuplicateKey:   duplicate.Key,
		})
	}
	slices.SortFunc(output.FollowUps, func(a, b github.ReviewFollowUp) int { return a.Finding - b.Finding })
	for i, finding := range found.Findings {
		at, _ := finding.At.location()
		if checks[i].Holds == "no" {
			output.Findings = append(output.Findings, github.ReviewFinding{At: at, Refuted: true, Reason: reviewLine(checks[i].Reason)})
			continue
		}
		finding = finding.verified(checks[i], rv.Dispositions[i])
		output.Findings = append(output.Findings, finding.output(at, slices.Contains(rv.Capped, i+1)))
	}
	return output
}

type spikeInvestigation struct {
	Answer       string            `json:"answer"`
	Followups    []json.RawMessage `json:"followups"`
	followUpKeys []string
}

// Read the same follow-ups for the brief and both layers of checker validation.
func readSpikeInvestigation(author *controlplane.AttemptRecord) (*spikeInvestigation, error) {
	if author == nil || author.Role != investigator || author.State != measures.StateSettled ||
		author.Settlement != measures.SettlementApplied || author.Outcome != measures.OutcomeDone {
		return nil, nil
	}
	var result spikeInvestigation
	if err := json.Unmarshal(author.Result, &result); err != nil {
		return nil, fmt.Errorf("decode Investigator result for head: %w", err)
	}
	for _, draft := range result.Followups {
		var followUp struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(draft, &followUp); err != nil {
			return nil, fmt.Errorf("decode Investigator follow-up key: %w", err)
		}
		if issues.ValidDraftKey(followUp.Key) {
			result.followUpKeys = append(result.followUpKeys, followUp.Key)
		}
	}
	return &result, nil
}

func reviewResultContext(role string, earlier Review, previous []findingResult, current reviewerResult, investigation *spikeInvestigation) *controlplane.ResultContext {
	if role != checker {
		return &controlplane.ResultContext{LaterRound: earlier.Generation != 0, EarlierFindings: len(previous)}
	}
	c := &controlplane.ResultContext{Elsewhere: make([][]field.Location, len(current.Findings))}
	if investigation != nil {
		c.FollowUpKeys = investigation.followUpKeys
	}
	for i, finding := range current.Findings {
		c.Elsewhere[i] = siteLocations(finding.Elsewhere)
	}
	return c
}

func appendReviewFindings(brief *strings.Builder, findings []findingResult) {
	var encoded strings.Builder
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	for i, finding := range findings {
		encoded.Reset()
		_ = encoder.Encode(finding) // The finding consists only of JSON values.
		fmt.Fprintf(brief, "\nFinding %d\n\n%s\n", i+1, field.CodeBlock(strings.TrimSuffix(encoded.String(), "\n")))
	}
}

func reviewFindingsBrief(earlier Review, previous []findingResult, current reviewerResult) string {
	var brief strings.Builder
	if earlier.Generation != 0 {
		fmt.Fprintf(&brief, "\n## Earlier verified review findings at %s\n", earlier.Head)
		appendReviewFindings(&brief, previous)
	}
	if len(current.Findings) != 0 {
		brief.WriteString("\n## Current review findings\n")
		appendReviewFindings(&brief, current.Findings)
	}
	return brief.String()
}

func fixReviewBrief(f Facts) (string, error) {
	rv := f.verdictReview()
	if rv.Reviewer == "" || rv.Verdict != review.Changes && rv.Verdict != review.Design {
		return "", nil
	}
	found, checks, err := recordedReviewResults(rv, f.Attempts)
	if err != nil {
		return "", err
	}
	findings := slices.DeleteFunc(verifiedFindings(rv, found, checks), func(f findingResult) bool {
		return f.Disposition != review.Block && f.Disposition != review.Nit
	})
	var brief strings.Builder
	if len(findings) != 0 {
		fmt.Fprintf(&brief, "\n## Verified review findings at %s\n", rv.Head)
		appendReviewFindings(&brief, findings)
	}
	if rv.Verdict == review.Design && found.OpenDecision != "" {
		fmt.Fprintf(&brief, "\n## Open decision\n\n%s\n", reviewProse(found.OpenDecision).Markdown())
	}
	return brief.String(), nil
}
