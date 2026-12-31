package measures

import (
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/review"
)

// ReviewRecords holds the recorded inputs to the review measures.
type ReviewRecords struct {
	Sequences   []ReviewSequence
	RiskyMerges []RiskyMerge
	Bugs        []ReviewBug
}

type ReviewProfiles struct {
	Finder, Checker string
}

type ReviewRound struct {
	Generation int64
	Role       string
	ReviewProfiles
	Findings []ReviewFinding
}

type ReviewFinding struct {
	Reported            review.Facts
	Checked             *review.Check
	Holds               bool
	ReportedDisposition review.Disposition
	CheckedDisposition  review.Disposition
}

type ReviewEnd string

const (
	ReviewMerged     ReviewEnd = "merged"
	ReviewClosed     ReviewEnd = "closed"
	ReviewDesign     ReviewEnd = "design"
	ReviewRoundLimit ReviewEnd = "round_limit"
)

var reviewEnds = []ReviewEnd{ReviewMerged, ReviewClosed, ReviewDesign, ReviewRoundLimit}

type ReviewSequence struct {
	Issue, PR int
	Plan      int64
	End       ReviewEnd
	Triage    string
	Rounds    []ReviewRound
}

type RiskyMerge struct {
	PR     int
	Merged time.Time
	ReviewProfiles
}

type ReviewBug struct {
	Issue, PR int
	Created   time.Time
}

type ReviewProfileKey struct {
	By, Profile string
}

type ReviewRoleKey struct {
	ReviewProfileKey
	Role string
}

type ReviewSequenceTotals struct {
	Ends         map[ReviewEnd]int
	MergedRounds int
}

type ReviewFindingTotals struct {
	Holds, Refuted int
	Corrections    map[string]int
	Dispositions   map[string]int
}

type ReviewDefectTotals struct {
	RiskyChanges, EscapedDefects int
}

type ReviewFigures struct {
	Sequences map[ReviewRoleKey]ReviewSequenceTotals
	Findings  map[ReviewRoleKey]ReviewFindingTotals
	Defects   map[ReviewProfileKey]ReviewDefectTotals

	sequences []countedSequence
	reviews   []countedReview
	merges    []countedMerge
}

type countedSequence struct {
	Issue, PR int
	Plan      int64
	Role      string
	ReviewProfiles
	End            ReviewEnd
	Triage         string
	Rounds         int
	ProfileChanged bool
}

type countedReview struct {
	PR         int
	Generation int64
	Role       string
	ReviewProfiles
	Findings    []int
	Corrections map[string][]int
	Directions  map[string][]int
}

type countedMerge struct {
	RiskyMerge
	Defects []int
}

const (
	originField      = "origin"
	triggerField     = "trigger"
	consequenceField = "consequence"
	elsewhereField   = "elsewhere"
	refutedField     = "refuted"

	blockToNonBlock = "block_to_non_block"
	nonBlockToBlock = "non_block_to_block"
	otherDirection  = "other"
)

var (
	correctionFields      = []string{originField, triggerField, consequenceField, elsewhereField, refutedField}
	dispositionDirections = []string{blockToNonBlock, nonBlockToBlock, otherDirection}
)

func (p ReviewProfiles) each(visit func(ReviewProfileKey)) {
	if p.Finder != "" {
		visit(ReviewProfileKey{"finder", p.Finder})
	}
	if p.Checker != "" {
		visit(ReviewProfileKey{"checker", p.Checker})
	}
}

func computeReviews(records ReviewRecords, now time.Time) ReviewFigures {
	f := ReviewFigures{
		Sequences: map[ReviewRoleKey]ReviewSequenceTotals{},
		Findings:  map[ReviewRoleKey]ReviewFindingTotals{},
		Defects:   map[ReviewProfileKey]ReviewDefectTotals{},
	}
	for _, sequence := range records.Sequences {
		if sequence.End != "" && len(sequence.Rounds) > 0 {
			f.addSequence(sequence)
		}
		for _, round := range sequence.Rounds {
			if len(round.Findings) > 0 {
				f.addFindings(sequence.PR, round)
			}
		}
	}
	f.addDefects(records, now)
	return f
}

func (f *ReviewFigures) addSequence(sequence ReviewSequence) {
	first := sequence.Rounds[0]
	changed := slices.ContainsFunc(sequence.Rounds[1:], func(round ReviewRound) bool {
		return round.Role != first.Role || round.Finder != first.Finder ||
			round.Checker != "" && round.Checker != first.Checker
	})
	f.sequences = append(f.sequences, countedSequence{
		Issue:          sequence.Issue,
		PR:             sequence.PR,
		Plan:           sequence.Plan,
		Role:           first.Role,
		ReviewProfiles: first.ReviewProfiles,
		End:            sequence.End,
		Triage:         sequence.Triage,
		Rounds:         len(sequence.Rounds),
		ProfileChanged: changed,
	})
	first.each(func(profile ReviewProfileKey) {
		key := ReviewRoleKey{profile, first.Role}
		total := f.Sequences[key]
		if total.Ends == nil {
			total.Ends = map[ReviewEnd]int{}
		}
		total.Ends[sequence.End]++
		if sequence.End == ReviewMerged {
			total.MergedRounds += len(sequence.Rounds)
		}
		f.Sequences[key] = total
	})
}

func (f *ReviewFigures) addFindings(pr int, round ReviewRound) {
	counted := countedReview{
		PR:             pr,
		Generation:     round.Generation,
		Role:           round.Role,
		ReviewProfiles: round.ReviewProfiles,
		Corrections:    map[string][]int{},
		Directions:     map[string][]int{},
	}
	for i, finding := range round.Findings {
		number := i + 1
		counted.Findings = append(counted.Findings, number)
		for _, field := range correctedFields(finding) {
			counted.Corrections[field] = append(counted.Corrections[field], number)
		}
		if direction := dispositionDirection(finding); direction != "" {
			counted.Directions[direction] = append(counted.Directions[direction], number)
		}
	}
	f.reviews = append(f.reviews, counted)
	round.each(func(profile ReviewProfileKey) {
		key := ReviewRoleKey{profile, round.Role}
		total := f.Findings[key]
		if total.Corrections == nil {
			total.Corrections = map[string]int{}
			total.Dispositions = map[string]int{}
		}
		refuted := len(counted.Corrections[refutedField])
		total.Refuted += refuted
		total.Holds += len(counted.Findings) - refuted
		for field, findings := range counted.Corrections {
			total.Corrections[field] += len(findings)
		}
		for direction, findings := range counted.Directions {
			total.Dispositions[direction] += len(findings)
		}
		f.Findings[key] = total
	})
}

func correctedFields(finding ReviewFinding) []string {
	if !finding.Holds {
		return []string{refutedField}
	}
	reported, checked := finding.Reported, finding.Checked
	if checked == nil {
		return nil
	}
	var fields []string
	if checked.Origin != reported.Origin {
		fields = append(fields, originField)
	}
	if checked.Trigger != reported.Trigger {
		fields = append(fields, triggerField)
	}
	if checked.Consequence != reported.Consequence {
		fields = append(fields, consequenceField)
	}
	if !maps.Equal(siteSet(reported.Elsewhere), siteSet(checked.Confirmed)) {
		fields = append(fields, elsewhereField)
	}
	return fields
}

func siteSet(sites []field.Location) map[field.Location]struct{} {
	set := make(map[field.Location]struct{}, len(sites))
	for _, site := range sites {
		set[site] = struct{}{}
	}
	return set
}

func dispositionDirection(finding ReviewFinding) string {
	switch {
	case !finding.Holds || finding.ReportedDisposition == finding.CheckedDisposition:
		return ""
	case finding.ReportedDisposition == review.Block:
		return blockToNonBlock
	case finding.CheckedDisposition == review.Block:
		return nonBlockToBlock
	default:
		return otherDirection
	}
}

func (f *ReviewFigures) addDefects(records ReviewRecords, now time.Time) {
	const horizon = 90 * 24 * time.Hour
	bugsByPR := map[int][]ReviewBug{}
	for _, bug := range records.Bugs {
		bugsByPR[bug.PR] = append(bugsByPR[bug.PR], bug)
	}
	for _, merge := range records.RiskyMerges {
		cutoff := merge.Merged.Add(horizon)
		if merge.Merged.IsZero() || cutoff.After(now) {
			continue
		}
		counted := countedMerge{RiskyMerge: merge}
		for _, bug := range bugsByPR[merge.PR] {
			if !bug.Created.Before(merge.Merged) && !bug.Created.After(cutoff) {
				counted.Defects = append(counted.Defects, bug.Issue)
			}
		}
		slices.Sort(counted.Defects)
		f.merges = append(f.merges, counted)
		merge.each(func(profile ReviewProfileKey) {
			total := f.Defects[profile]
			total.RiskyChanges++
			total.EscapedDefects += len(counted.Defects)
			f.Defects[profile] = total
		})
	}
}
