package review

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

type moveCandidate struct {
	number int // the current finding's number
	from   ledger.Location
	file   string
}

// moveCandidates finds added lines that carry a capped follow-up at a different
// path whose cited line disappeared. The checker decides whether the failure
// itself survived the move.
func (r *reviewing) moveCandidates(ctx context.Context, findings []finderFinding) ([]moveCandidate, error) {
	earlier := r.o.Review
	if earlier == nil || r.added == nil || r.own == nil {
		return nil, nil
	}
	from, head := earlier.Head, r.o.PR.Head.SHA
	if earlier.Carried != nil {
		from = earlier.Carried.Origin // CarryReview keeps locations from the original review
	}
	var moves []moveCandidate
	for i, f := range findings {
		carries, _ := strconv.Atoi(answers.Deref(f.Carries)) // validated as null or an earlier finding number
		if carries == 0 || !r.added[f.At.Path][f.At.Line] {
			continue
		}
		prior := earlier.Findings[carries-1]
		if prior.Disposition != reviewpolicy.FollowUp || !prior.Capped || prior.Path == f.At.Path {
			continue
		}
		file, err := r.movedFile(ctx, from, head, prior.Location)
		if err != nil {
			if jobs.Stopping(ctx, err) {
				return nil, err
			}
			r.log.Warn("read move evidence without applying the move cap", "issue", r.o.Issue.Number, "from", from, "head", head, "path", prior.Path, "err", err)
			continue
		}
		if file != "" {
			moves = append(moves, moveCandidate{number: i + 1, from: prior.Location, file: file})
		}
	}
	return moves, nil
}

func (r *reviewing) movedFile(ctx context.Context, from, head string, at ledger.Location) (string, error) {
	shifts, err := r.git.LineChanges(ctx, from, head, []string{at.Path})
	if err != nil {
		return "", err
	}
	if len(answers.CurrentLocations(shifts, []ledger.Location{at})) > 0 {
		return "", nil
	}
	lines, found, err := r.git.BlobLines(ctx, from, at.Path)
	if err != nil || !found || at.Line < 1 || at.Line > len(lines) {
		return "", err
	}
	return strings.Join(lines, ""), nil
}

const movedFailuresField = "moved_failures"

func withMovedFailures(schema json.RawMessage) (json.RawMessage, error) {
	extended, err := answers.AddRequiredProperty(schema, movedFailuresField, json.RawMessage(`{
		"type":"array",
		"items":{
			"type":"object",
			"properties":{
				"finding":{"type":"string","pattern":"^[1-9][0-9]*$"},
				"comparison":{"type":"string","enum":["same","worse","unclear"]}
			},
			"required":["finding","comparison"],
			"additionalProperties":false
		}
	}`))
	if err != nil {
		return nil, fmt.Errorf("checker schema: %w", err)
	}
	return extended, nil
}

// verifyMovedFailures requires a comparison for each candidate and records a
// verified move only for findings the checker says still hold.
func verifyMovedFailures(moves []moveCandidate, entries []map[string]string, checks []findingCheck) []string {
	if len(moves) == 0 {
		return nil
	}
	expected := make(map[string]moveCandidate, len(moves))
	for _, move := range moves {
		expected[strconv.Itoa(move.number)] = move
	}
	seen := make(map[string]bool, len(moves))
	var problems []string
	for i, entry := range entries {
		path := fmt.Sprintf("%s[%d]", movedFailuresField, i)
		number, comparison := entry["finding"], entry["comparison"]
		move, ok := expected[number]
		switch {
		case !ok:
			problems = append(problems, path+".finding: cite a finding listed for move comparison")
		case seen[number]:
			problems = append(problems, path+".finding: give only one entry per candidate")
		case len(entry) != 2 || comparison != "same" && comparison != "worse" && comparison != "unclear":
			problems = append(problems, path+": give only finding and comparison, with comparison set to same, worse or unclear")
		case comparison == "same" && checks[move.number-1].Holds:
			checks[move.number-1].MovedFrom = &move.from
		}
		seen[number] = true
	}
	for _, move := range moves {
		if !seen[strconv.Itoa(move.number)] {
			problems = append(problems, fmt.Sprintf("%s: give a comparison for finding %d", movedFailuresField, move.number))
		}
	}
	return problems
}
