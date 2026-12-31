package measures

import (
	"strconv"
	"strings"
)

var (
	reviewSequencesDesc    = desc("review_sequences", "Ended review sequences by their first round's profiles.", "by", "profile", "role", "end")
	reviewMergedRoundsDesc = desc("review_merged_sequence_rounds", "Rounds in review sequences that ended in a merge.", "by", "profile", "role")
	reviewFindingsDesc     = desc("review_findings", "Findings with recorded facts by whether the checker found they held.", "by", "profile", "role", "holds")
	reviewCorrectionsDesc  = desc("review_corrected_findings", "Recorded findings the checker corrected or refuted.", "by", "profile", "role", "field")
	reviewDispositionsDesc = desc("review_disposition_changes", "Differences between the two recorded dispositions of a finding that held.", "by", "profile", "role", "direction")
	reviewRiskyChangesDesc = desc("review_risky_changes", "Approved risky changes merged at least 90 days ago.", "by", "profile")
	reviewEscapedDesc      = desc("review_escaped_defects", "Bug issues attributed to those changes within 90 days of merge.", "by", "profile")

	reviewSequenceDesc = desc("review_sequence", "Rounds in one ended review sequence.",
		"issue", "pr", "plan", "role", "finder", "checker", "end", "profile_changed", "triage")
	reviewCountedDesc = desc("review_counted_findings", "Findings counted in one review, with finding numbers for each measure.",
		append(append([]string{"pr", "review", "role", "finder", "checker", "findings"}, correctionFields...), dispositionDirections...)...)
	reviewRiskyChangeDesc = desc("review_risky_change", "Bug issues attributed to one approved risky change.", "pr", "finder", "checker", "defects")

	reviewDescs = []*descriptor{
		reviewSequencesDesc,
		reviewMergedRoundsDesc,
		reviewFindingsDesc,
		reviewCorrectionsDesc,
		reviewDispositionsDesc,
		reviewRiskyChangesDesc,
		reviewEscapedDesc,
		reviewSequenceDesc,
		reviewCountedDesc,
		reviewRiskyChangeDesc,
	}
)

func collectReviews(f ReviewFigures, gauge func(*descriptor, float64, ...string)) {
	for key, totals := range f.Sequences {
		for _, end := range reviewEnds {
			gauge(reviewSequencesDesc, float64(totals.Ends[end]), key.By, key.Profile, key.Role, string(end))
		}
		gauge(reviewMergedRoundsDesc, float64(totals.MergedRounds), key.By, key.Profile, key.Role)
	}
	for key, totals := range f.Findings {
		gauge(reviewFindingsDesc, float64(totals.Holds), key.By, key.Profile, key.Role, "true")
		gauge(reviewFindingsDesc, float64(totals.Refuted), key.By, key.Profile, key.Role, "false")
		for _, field := range correctionFields {
			gauge(reviewCorrectionsDesc, float64(totals.Corrections[field]), key.By, key.Profile, key.Role, field)
		}
		for _, direction := range dispositionDirections {
			gauge(reviewDispositionsDesc, float64(totals.Dispositions[direction]), key.By, key.Profile, key.Role, direction)
		}
	}
	for key, totals := range f.Defects {
		gauge(reviewRiskyChangesDesc, float64(totals.RiskyChanges), key.By, key.Profile)
		gauge(reviewEscapedDesc, float64(totals.EscapedDefects), key.By, key.Profile)
	}
	for _, row := range f.sequences {
		gauge(reviewSequenceDesc, float64(row.Rounds), strconv.Itoa(row.Issue), strconv.Itoa(row.PR),
			strconv.FormatInt(row.Plan, 10), row.Role, row.Finder, row.Checker, string(row.End),
			strconv.FormatBool(row.ProfileChanged), row.Triage)
	}
	for _, row := range f.reviews {
		labels := []string{
			strconv.Itoa(row.PR),
			strconv.FormatInt(row.Generation, 10),
			row.Role,
			row.Finder,
			row.Checker,
			numberList(row.Findings),
		}
		for _, field := range correctionFields {
			labels = append(labels, numberList(row.Corrections[field]))
		}
		for _, direction := range dispositionDirections {
			labels = append(labels, numberList(row.Directions[direction]))
		}
		gauge(reviewCountedDesc, float64(len(row.Findings)), labels...)
	}
	for _, row := range f.merges {
		gauge(reviewRiskyChangeDesc, float64(len(row.Defects)), strconv.Itoa(row.PR), row.Finder, row.Checker, numberList(row.Defects))
	}
}

func numberList(numbers []int) string {
	var list strings.Builder
	for i, number := range numbers {
		if i > 0 {
			list.WriteByte(',')
		}
		list.WriteString(strconv.Itoa(number))
	}
	return list.String()
}
