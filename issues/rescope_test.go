package issues

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/review"
)

// Reject literal comparisons, whitespace-only normalization, and matches
// that accept a substring or a change in wording.
func TestSameOutcome(t *testing.T) {
	const quote = "A user can export a report."
	const wrapped = "A user can export\n  a report."
	for _, tc := range []struct {
		name, a, b string
		want       bool
	}{
		{"wrapped first", wrapped, quote, true},
		{"wrapped second", quote, wrapped, true},
		{"list marker", "- " + quote, quote, true},
		{"empty", "", quote, false},
		{"substring", quote, "A user can export a report. The export is logged.", false},
		{"changed word", quote, "A user can print a report.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameOutcome(tc.a, tc.b); got != tc.want {
				t.Errorf("SameOutcome(%q, %q) = %t, want %t", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

// Reject a validator that accepts an unchanged scope, searches the whole body
// for the quote, or permits either side of the split to lack its criteria.
func TestValidateCeilingSplit(t *testing.T) {
	const (
		moved     = "A user can export a report."
		remaining = "A user can print a report."
		source    = "Export and print.\n\n**Done when:**\n- " + moved + "\n- " + remaining
		part      = "Export.\n\n**Done when:** " + moved
		remainder = "Print.\n\n**Done when:** " + remaining
	)
	for _, tc := range []struct {
		name, source, part, remainder, quote, section, refusal string
	}{
		{"Done when", source, part, remainder, moved, "Done when", ""},
		{
			"Acceptance criteria heading",
			"## Acceptance criteria\n- " + moved + "\n- " + remaining,
			"## Acceptance criteria\n- " + moved,
			"### acceptance criteria ###\n- " + remaining, moved, "Acceptance criteria", "",
		},
		{
			"configured custom section",
			"**Verify:**\n- " + moved + "\n- " + remaining,
			"**Verify:** " + moved, "## Verify\n" + remaining, moved, "Verify", "",
		},
		{"metadata-only rewrite after caller strips metadata", source, part, "\n" + source + "\n", moved, "Done when", "unchanged"},
		{"empty quote", source, part, remainder, "", "Done when", "nonempty"},
		{"whitespace quote", source, part, remainder, " \t\n", "Done when", "nonempty"},
		{"list marker quote", source, part, remainder, "-", "Done when", "nonempty"},
		{"invented quote", source, part, remainder, "A user can email a report.", "Done when", "source"},
		{"quote outside source section", moved + "\n\n**Done when:** " + remaining, part, remainder, moved, "Done when", "source"},
		{"quote after source section", "**Done when:** " + remaining + "\n**Design:** " + moved, part, remainder, moved, "Done when", "source"},
		{"quote inside source fence", "**Done when:** " + remaining + "\n```\n" + moved + "\n```", part, remainder, moved, "Done when", "source"},
		{"part missing outcome", source, "**Done when:** " + remaining, remainder, moved, "Done when", "first part"},
		{"quote outside part section", source, moved + "\n\n**Done when:** " + remaining, remainder, moved, "Done when", "first part"},
		{"remainder retains outcome", source, part, "Different scope.\n**Done when:** " + moved + "\n- " + remaining, moved, "Done when", "omit"},
		{"remainder lacks section", source, part, remaining, moved, "Done when", "substantive"},
		{"remainder empty criteria", source, part, "**Done when:**\n\n**Design:** " + remaining, moved, "Done when", "substantive"},
		{"remainder list markers only", source, part, "**Done when:**\n-\n1.", moved, "Done when", "substantive"},
		{"remainder fenced criteria only", source, part, "**Done when:**\n~~~\n" + remaining + "\n~~~", moved, "Done when", "substantive"},
		{"quote in remainder outside acceptance section", source, part, remainder + "\n**Design:** " + moved, moved, "Done when", ""},
		{
			"source hard wraps outcome",
			"## Acceptance criteria\n- A user can export\n  a report.\n- " + remaining,
			"## Acceptance criteria\n- " + moved,
			"## Acceptance criteria\n- " + remaining, moved, "Acceptance criteria", "",
		},
		{"part hard wraps outcome", source, "**Done when:**\n1. A user can export\n   a report.", remainder, moved, "Done when", ""},
		{"quote itself wraps", source, part, remainder, "A user can export\n  a report.", "Done when", ""},
		{"distinct remaining outcome contains quote", source, part, "**Done when:** The log contains the message \"" + moved + "\"", moved, "Done when", ""},
		{
			"distinct remaining outcome starts with quote", source, part,
			"**Done when:** A user can export a report template.", "A user can export a report", "Done when", "",
		},
		{"remainder retains wrapped outcome", source, part, "**Done when:**\n* " + remaining + "\n* A user can export\n  a report.", moved, "Done when", "omit"},
		{"remainder retains checklist outcome", source, part, "**Done when:**\n- [ ] " + moved + "\n- [x] " + remaining, moved, "Done when", "omit"},
		{"remainder checklist markers only", source, part, "**Done when:**\n- [ ]\n- [x]", moved, "Done when", "substantive"},
		{"remainder retains standalone sentence", source, part, "**Done when:** " + remaining + " " + moved, moved, "Done when", "omit"},
		{"remainder retains quote without terminal punctuation", source, part, part, "A user can export a report", "Done when", "omit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCeilingSplit(tc.source, tc.part, tc.remainder, tc.quote, tc.section)
			if tc.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("error = %v, want refusal containing %q", err, tc.refusal)
			}
		})
	}
}

const (
	replaceExport     = "The user can export a report."
	replacePrint      = "The user can print a report."
	replaceArchive    = "The user can archive a report."
	replaceConstraint = "Every operation records who requested it."
	replaceDesign     = "docs/design/reports.md#operations"
)

func replacementPart(key, body, outcome string) ReplacementPart {
	return ReplacementPart{
		Key: key, Draft: Draft{Kind: "task", Text: Text{Title: key, Body: body}},
		Outcome: outcome, Design: replaceDesign,
	}
}

// Reject a reader that treats hard wraps as separate items, loses a shared
// introduction, or numbers fenced examples and text from the next section.
func TestReplacementAcceptanceItems(t *testing.T) {
	body := "Context.\n\n## Acceptance criteria\n\n" +
		"During a confirmed session:\n\n1. The user can export\n   a report.\n2. " + replacePrint +
		"\n\n~~~\n- Ignore the example.\n~~~\n\n" + replaceArchive + "\n\n**Design:** " + replaceDesign
	want := []AcceptanceItem{
		{1, "During a confirmed session:"},
		{2, replaceExport},
		{3, replacePrint},
		{4, replaceArchive},
	}
	if got := AcceptanceItems(body, "Acceptance criteria"); !slices.Equal(got, want) {
		t.Fatalf("AcceptanceItems = %#v, want %#v", got, want)
	}
}

// Reject a validator that requires one whole paragraph per part or derives
// dependency order from source criteria or keys instead of the draft list.
func TestValidateReplacementOrder(t *testing.T) {
	body := replaceConstraint + "\n\n**Done when:** " + replaceExport + "\n" + replacePrint +
		"\n\n- " + replaceArchive
	account := ReplacementAccount{
		Parts: []ReplacementPart{
			replacementPart("print", replaceConstraint+"\n\n**Done when:** "+replacePrint, replacePrint),
			replacementPart("export", "## Done when\n- The user can export\n  a report.", replaceExport),
			replacementPart("archive", "**Done when:** "+replaceArchive, replaceArchive),
		},
		Criteria: []ReplacementSpan{
			{1, replaceExport, "export"},
			{1, replacePrint, "print"},
			{2, replaceArchive, "archive"},
		},
		Requirements: []ReplacementRequirement{{replaceConstraint, []string{"print"}}},
	}
	links, err := ValidateReplacement(body, "Done when", 8, nil, account)
	if err != nil {
		t.Fatal(err)
	}
	want := []ReplacementLink{{PartKey: "export", PredecessorKey: "print"}, {PartKey: "archive", PredecessorKey: "export"}}
	if !slices.Equal(links, want) {
		t.Fatalf("links = %#v, want %#v", links, want)
	}
}

// Reject a validator that loses the introduction or accepts it as a delivery
// in its own right. The second part can restate the condition in its own words.
func TestValidateReplacementLeadIn(t *testing.T) {
	const leadIn = "During a confirmed session:"
	body := "## Acceptance criteria\n" + leadIn + "\n\n- " + replaceExport + "\n- " + replacePrint
	account := ReplacementAccount{
		Parts: []ReplacementPart{
			replacementPart("export", "## Acceptance criteria\n"+leadIn+"\n- "+replaceExport, replaceExport),
			replacementPart("print", "## Acceptance criteria\nWith a confirmed session, printing is available. "+replacePrint, replacePrint),
		},
		Criteria: []ReplacementSpan{
			{1, leadIn, "export"},
			{2, replaceExport, "export"},
			{3, replacePrint, "print"},
		},
	}
	if _, err := ValidateReplacement(body, "Acceptance criteria", 8, nil, account); err != nil {
		t.Fatal(err)
	}
	account.Parts[0].Body = "## Acceptance criteria\n" + leadIn
	account.Parts[1].Body += "\n- " + replaceExport
	account.Criteria[1].PartKey = "print"
	if _, err := ValidateReplacement(body, "Acceptance criteria", 8, nil, account); err == nil {
		t.Fatal("accepted a standalone lead-in as a delivery")
	}
}

// Reject an account that silently drops or rewrites source text, invents
// edges, or treats a proposed finding as a confirmed current blocker.
func TestValidateReplacementRefusals(t *testing.T) {
	const body = replaceConstraint + "\n\n**Done when:** " + replaceExport + " " + replacePrint
	const wrappedConstraint = "Every operation records\nwho requested it."
	findings := []ScopeFinding{
		{ID: "review-a/1", Disposition: review.Block, Provenance: FindingCarried},
		{ID: "review-a/2"}, // Refuted.
		{ID: "review-a/3", Disposition: review.FollowUp},
		{ID: "review-a/4", Disposition: review.Block, Provenance: FindingNew},
	}
	for _, tc := range []struct {
		name, message string
		change        func(*ReplacementAccount)
	}{
		{"valid", "", func(a *ReplacementAccount) {}},
		{"missing text", "reconstruct", func(a *ReplacementAccount) {
			a.Criteria = a.Criteria[:1]
		}},
		{"missing qualification", "reconstruct", func(a *ReplacementAccount) {
			a.Criteria[0].Quote = "The user can export"
		}},
		{"changed punctuation", "reconstruct", func(a *ReplacementAccount) {
			a.Criteria[0].Quote = "The user can export a report!"
			a.Parts[0].Body = strings.Replace(a.Parts[0].Body, replaceExport, a.Criteria[0].Quote, 1)
		}},
		{"out of order", "source order", func(a *ReplacementAccount) {
			a.Criteria[0], a.Criteria[1] = a.Criteria[1], a.Criteria[0]
		}},
		{"unknown item", "unexpected", func(a *ReplacementAccount) {
			a.Criteria = append(a.Criteria, ReplacementSpan{2, replaceExport, "export"})
		}},
		{"unknown part", "unknown part", func(a *ReplacementAccount) {
			a.Criteria[0].PartKey = "other"
		}},
		{"outside acceptance section", "does not contain", func(a *ReplacementAccount) {
			a.Parts[0].Body = replaceExport + "\n\n**Done when:** Request history is available."
		}},
		{"duplicate owner", "both contain", func(a *ReplacementAccount) {
			a.Parts[1].Body += "\n- " + replaceExport
		}},
		{"whole-scope copy", "both contain", func(a *ReplacementAccount) {
			a.Parts[0].Body = body
		}},
		{"missing outcome", "substantive outcome", func(a *ReplacementAccount) {
			a.Parts[0].Outcome = " - "
		}},
		{"part with no assigned criterion", "own an acceptance outcome", func(a *ReplacementAccount) {
			a.Parts = append(a.Parts, replacementPart("archive", "**Done when:** "+replaceArchive, replaceArchive))
		}},
		{"missing design", "design reference", func(a *ReplacementAccount) {
			a.Parts[0].Design = " "
		}},
		{"invented source requirement", "quote the source", func(a *ReplacementAccount) {
			a.Requirements[0].Quote = "Record all operations in the audit log."
		}},
		{"weakened destination requirement", "destination containing", func(a *ReplacementAccount) {
			a.Parts[0].Body = strings.Replace(a.Parts[0].Body, wrappedConstraint, "Some operations record who requested them.", 1)
		}},
		{"requirement only in a fenced example", "destination containing", func(a *ReplacementAccount) {
			a.Parts[0].Body = strings.Replace(a.Parts[0].Body, wrappedConstraint, "```\n"+replaceConstraint+"\n```", 1)
		}},
		{"missing destination", "needs a destination", func(a *ReplacementAccount) {
			a.Requirements[0].PartKeys = nil
		}},
		{"unknown destination", "destination containing", func(a *ReplacementAccount) {
			a.Requirements[0].PartKeys[0] = "unfiled"
		}},
		{"duplicate destination", "distinct destination", func(a *ReplacementAccount) {
			a.Requirements[0].PartKeys = []string{"export", "export"}
		}},
		{"unassigned blocker", "missing a regression case", func(a *ReplacementAccount) {
			a.Findings = a.Findings[:1]
		}},
		{"blank regression", "owning part and a regression case", func(a *ReplacementAccount) {
			a.Findings[0].Case = "\n "
		}},
		{"regression against an unknown part", "owning part and a regression case", func(a *ReplacementAccount) {
			a.Findings[0].PartKey = "archive"
		}},
		{"refuted finding", "not an unassigned current checked blocker", func(a *ReplacementAccount) {
			a.Findings[0].FindingID = "review-a/2"
		}},
		{"follow-up finding", "not an unassigned current checked blocker", func(a *ReplacementAccount) {
			a.Findings[0].FindingID = "review-a/3"
		}},
		{"invented finding", "not an unassigned current checked blocker", func(a *ReplacementAccount) {
			a.Findings[0].FindingID = "review-a/5"
		}},
		{"duplicate regression", "not an unassigned current checked blocker", func(a *ReplacementAccount) {
			a.Findings = append(a.Findings, a.Findings[0])
		}},
		{"direct task", "planned task", func(a *ReplacementAccount) {
			a.Parts[0].NoPlan = true
		}},
		{"non-task", "planned task", func(a *ReplacementAccount) {
			a.Parts[0].Kind = "design"
		}},
		{"supplied predecessor", "placement or dependencies", func(a *ReplacementAccount) {
			a.Parts[1].After = []string{"export"}
		}},
		{"external prerequisite", "placement or dependencies", func(a *ReplacementAccount) {
			a.Parts[0].BlockedBy = []int{25}
		}},
		{"duplicate key", "repeated replacement part key", func(a *ReplacementAccount) {
			a.Parts[1].Key = "export"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := ReplacementAccount{
				Parts: []ReplacementPart{
					replacementPart("export", wrappedConstraint+"\n\n**Done when:** "+replaceExport, replaceExport),
					replacementPart("print", replaceConstraint+"\n\n**Done when:** "+replacePrint, replacePrint),
				},
				Criteria:     []ReplacementSpan{{1, replaceExport, "export"}, {1, replacePrint, "print"}},
				Requirements: []ReplacementRequirement{{replaceConstraint, []string{"export", "print"}}},
				Findings: []ReplacementRegression{
					{"review-a/1", "export", "Check the result after an interrupted export."},
					{"review-a/4", "print", "Check that printing produces a complete report."},
				},
			}
			tc.change(&account)
			_, err := ValidateReplacement(body, "Done when", 8, findings, account)
			if tc.message == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want refusal containing %q", err, tc.message)
			}
		})
	}
}

// Reject implementations that use eight without the filing cap or apply
// the filing cap without the design's eight-part maximum.
func TestValidateReplacementBatchBounds(t *testing.T) {
	const section = "**Done when:**\n"
	var account ReplacementAccount
	var criteria []string
	for _, key := range []string{"ads", "alerts", "billing", "calendar", "delivery", "estimates", "filing", "groups", "history"} {
		outcome := "An operator can retrieve " + key + "."
		account.Parts = append(account.Parts, replacementPart(key, section+outcome, outcome))
		account.Criteria = append(account.Criteria, ReplacementSpan{len(account.Parts), outcome, key})
		criteria = append(criteria, "- "+outcome)
	}
	for _, tc := range []struct {
		name       string
		count, cap int
		valid      bool
	}{
		{"one part", 1, 8, false},
		{"at smaller cap", 2, 2, true},
		{"over smaller cap", 3, 2, false},
		{"at design maximum", 8, 10, true},
		{"over design maximum", 9, 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := section + strings.Join(criteria[:tc.count], "\n")
			proposal := ReplacementAccount{Parts: account.Parts[:tc.count], Criteria: account.Criteria[:tc.count]}
			_, err := ValidateReplacement(body, "Done when", tc.cap, nil, proposal)
			switch {
			case tc.valid && err != nil:
				t.Fatal(err)
			case !tc.valid && (err == nil || !strings.Contains(err.Error(), "replacement parts")):
				t.Fatalf("error = %v, want a batch size refusal", err)
			}
		})
	}
}

// Reject a threshold check that can trigger with fewer than two new checked
// blockers, looks back past the last two rounds, or guesses missing metrics.
func TestAssessScopeEarly(t *testing.T) {
	first := []ScopeFinding{{ID: "first/1", Disposition: review.Block, Provenance: FindingNew}}
	second := []ScopeFinding{{ID: "second/1", Disposition: review.Block, Provenance: FindingNew}}
	carried := []ScopeFinding{{ID: "second/1", Disposition: review.Block, Provenance: FindingCarried}}
	unknown := []ScopeFinding{{ID: "second/1", Disposition: review.Block}}
	refuted := []ScopeFinding{{ID: "second/1", Provenance: FindingNew}}
	followUp := []ScopeFinding{{ID: "second/1", Disposition: review.FollowUp, Provenance: FindingNew}}
	rounds := [][]ScopeFinding{first, second}
	files19, files20, lines999, lines1000 := 19, 20, 999, 1000
	zero, belowHalf, half, total := 0.0, 4.99, 5.0, 10.0
	for _, tc := range []struct {
		name   string
		seen   ScopeObservations
		rounds [][]ScopeFinding
		want   bool
	}{
		{"exact files", ScopeObservations{Files: &files20}, rounds, true},
		{"below files", ScopeObservations{Files: &files19}, rounds, false},
		{"exact lines", ScopeObservations{ChangedLines: &lines1000}, rounds, true},
		{"below lines", ScopeObservations{ChangedLines: &lines999}, rounds, false},
		{"exact half", ScopeObservations{ReviewCharges: &half, TotalCharges: &total}, rounds, true},
		{"below half", ScopeObservations{ReviewCharges: &belowHalf, TotalCharges: &total}, rounds, false},
		{"no charges", ScopeObservations{ReviewCharges: &zero, TotalCharges: &zero}, rounds, false},
		{"unknown review charges", ScopeObservations{TotalCharges: &total}, rounds, false},
		{"unknown total charges", ScopeObservations{ReviewCharges: &half}, rounds, false},
		{"unknown observations", ScopeObservations{}, rounds, false},
		{"one round even with several blockers", ScopeObservations{Files: &files20}, [][]ScopeFinding{{first[0], second[0]}}, false},
		{"first round only", ScopeObservations{ReviewCharges: &half, TotalCharges: &total}, [][]ScopeFinding{first}, false},
		{"old rounds do not qualify", ScopeObservations{Files: &files20}, [][]ScopeFinding{first, second, carried}, false},
		{"last two rounds qualify", ScopeObservations{Files: &files20}, [][]ScopeFinding{refuted, first, second}, true},
		{"carried first blocker", ScopeObservations{Files: &files20}, [][]ScopeFinding{carried, first}, false},
		{"unknown provenance", ScopeObservations{Files: &files20}, [][]ScopeFinding{first, unknown}, false},
		{"refuted new finding", ScopeObservations{ChangedLines: &lines1000}, [][]ScopeFinding{first, refuted}, false},
		{"capped new finding", ScopeObservations{Files: &files20}, [][]ScopeFinding{first, followUp}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AssessScopeEarly(tc.seen, tc.rounds); got != tc.want {
				t.Fatalf("AssessScopeEarly = %t, want %t", got, tc.want)
			}
		})
	}
}
