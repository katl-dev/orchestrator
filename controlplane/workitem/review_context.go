package workitem

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/target"
)

type authorFollowUp struct {
	Key   string   `json:"key"`
	Kind  string   `json:"kind"`
	Title string   `json:"title"`
	Body  string   `json:"body"`
	Areas []string `json:"areas"`
}

// authorFollowUps returns the latest implementer delivery as of head. A
// mechanical move keeps that delivery in force, and a later unpushed attempt
// has no effect. A delivery with an empty set replaces the previous set.
func (r reviewController) authorFollowUps(ctx context.Context, attempts []controlplane.AttemptRecord, head string) ([]authorFollowUp, bool, error) {
	mover, push, err := r.headPush(ctx, attempts, head, true)
	if err != nil {
		return nil, false, err
	}
	// The branch can already show this head before the push outcome is saved.
	if push.Outcome == controlplane.PushPending {
		return nil, true, nil
	}
	if mover.ID != "" {
		i := slices.IndexFunc(attempts, func(a controlplane.AttemptRecord) bool { return a.ID == mover.ID })
		attempts = attempts[:i+1]
	}
	for _, a := range slices.Backward(attempts) {
		if a.Role != implementer || !a.WritesBranch {
			continue
		}
		if a.ID != mover.ID {
			pushes, err := r.store.Pushes(ctx, a.ID)
			if err != nil {
				return nil, false, err
			}
			if !slices.ContainsFunc(pushes, func(p controlplane.PushRecord) bool { return p.Outcome == controlplane.PushMoved }) {
				continue
			}
		}
		if busy(a) {
			return nil, true, nil
		}
		if a.State != measures.StateSettled || a.Settlement != measures.SettlementApplied || a.Outcome != measures.OutcomeDone || len(a.Result) == 0 {
			return nil, false, nil
		}
		var result struct {
			FollowUps []authorFollowUp `json:"follow_ups"`
		}
		if err := json.Unmarshal(a.Result, &result); err != nil {
			return nil, false, fmt.Errorf("decode implementer follow-ups for head: %w", err)
		}
		return result.FollowUps, false, nil
	}
	return nil, false, nil
}

func authorFollowUpKeys(drafts []authorFollowUp) []string {
	var keys []string
	for _, draft := range drafts {
		if issues.ValidDraftKey(draft.Key) {
			keys = append(keys, draft.Key)
		}
	}
	return keys
}

// Deliberate duplication: Brief.Drafts in kindling/internal/control/brief/records.go
// also shows the author's drafts in force. Share a renderer if their brief
// formats converge on the same fields and instructions.
func authorFollowUpBrief(drafts []authorFollowUp) string {
	if len(drafts) == 0 {
		return ""
	}
	var section strings.Builder
	section.WriteString("\n## Author follow-ups in force\n")
	for _, draft := range drafts {
		fmt.Fprintln(&section, field.CodeBlock(fmt.Sprintf("%s (%s)\n%s\n\n%s", draft.Key, draft.Kind, draft.Title, draft.Body)))
	}
	return section.String()
}

type reviewMatchSnapshot struct {
	finder  string
	brief   string
	numbers [][]int
}

func (r reviewController) checkerMatches(ctx context.Context, key controlplane.Key, batch filing.Batch, cfg target.Config, finder controlplane.AttemptRecord, found reviewerResult) (reviewMatchSnapshot, error) {
	if r.filer == nil {
		return reviewMatchSnapshot{}, nil
	}
	if cached, ok := r.reviewMatches[key.ID]; ok && cached.finder == finder.ID {
		return cached, nil
	}
	var indices []int
	for i, finding := range found.Findings {
		disposition := review.Decide(finding.facts()).Disposition
		if disposition == review.Structure {
			continue
		}
		finding.Disposition = disposition
		member := []reviewDraftMember{{number: i + 1, finding: finding}}
		section, _ := reviewDraftSection(cfg.Intake.RequiredSection, member)
		batch.Drafts = append(batch.Drafts, renderReviewDraft(cfg, finder.Generation, section, member))
		indices = append(indices, i)
	}
	var matches [][]issues.Issue
	if len(indices) != 0 {
		var err error
		matches, err = r.filer.StrongOpenIssues(ctx, batch)
		if err != nil {
			return reviewMatchSnapshot{}, err
		}
	}
	snapshot := renderCheckerMatches(len(found.Findings), indices, matches)
	snapshot.finder = finder.ID
	r.reviewMatches[key.ID] = snapshot
	return snapshot, nil
}

func renderCheckerMatches(findings int, indices []int, matches [][]issues.Issue) reviewMatchSnapshot {
	const heading = "\n## Strong open issue matches\n"
	// Leave space for the rest of the brief and the patch. Count both the
	// displayed citations and their packed int64 values in ResultContext.
	remaining := apitransport.MaxMessageSize/8 - len(heading) - 1
	snapshot := reviewMatchSnapshot{numbers: make([][]int, findings)}
	var summaries, refs strings.Builder
	seen := make(map[int]bool)
	for j, candidates := range matches {
		i := indices[j]
		prefix := fmt.Sprintf("\nFinding %d:", i+1)
		// Give later findings room for their own strongest matches.
		budget := remaining / (len(matches) - j)
		for _, issue := range candidates {
			ref := fmt.Sprintf(" #%d", issue.Number)
			var summary string
			if !seen[issue.Number] {
				paragraph := reviewDraftExcerpt(issues.FirstParagraph(issue.Body), 600)
				summary = field.CodeBlock(fmt.Sprintf("#%d %s\n\n%s", issue.Number, issue.Title, paragraph)) + "\n"
			}
			cost := len(prefix) + len(ref) + len(summary) + binary.MaxVarintLen64
			if cost > budget {
				break
			}
			budget -= cost
			remaining -= cost
			refs.WriteString(prefix)
			prefix = ""
			refs.WriteString(ref)
			summaries.WriteString(summary)
			snapshot.numbers[i] = append(snapshot.numbers[i], issue.Number)
			seen[issue.Number] = true
		}
	}
	if refs.Len() != 0 {
		snapshot.brief = heading + summaries.String() + refs.String() + "\n"
	}
	return snapshot
}
