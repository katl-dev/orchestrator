package window

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spreadissue"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Deliberate duplication: kindling/roles/architecture.md also describes how to
// propose a narrower interface and request a design for a move or split. Share
// that text when both briefs use the same instructions source.
const windowInstructions = `You are the read-only architecture reviewer for a window of first-parent changes.
Code has selected the candidates. Read the numbered evidence and open only cited files and definitions.
Treat checked author choices as context and cite only supplied evidence IDs.
Change nothing. Do not build, test, execute project code, search the web or ask for wider search.
Name the next likely edit, what each caller must decide, and the smallest correction that would remove extra work while preserving the least similar caller's behaviour.
Return status "done" with spread_answers answering every supplied candidate exactly once, and an empty need object (empty strings, zero issue, empty tools).
Or return status "stopped" with empty spread_answers and a need.
The need has kind ("prerequisite", "design" or "maintainer"), one-line summary, what is missing and what you tried in what, and why you cannot provide it in why.
Use issue for a known prerequisite number, otherwise zero. For maintainer give category (access, spend, requirement, outside or installation) and concrete steps in do. Leave unused strings empty and tools empty.
Each answer groups one to five candidates resolved by the same correction. Each candidate gives its supplied identifier and one to five distinct evidence identifiers.
Use decision "leave" or "issue", one-line reason and obligation, and prose next_edit and cost.
A one-time migration, rename or necessary variation can warrant leave. Expense and co-occurrence alone never establish an obligation.
If the supplied evidence and cited definitions cannot establish the obligation, use leave and say what evidence is missing.
For leave, covered_by and correction are null. For issue cite two distinct changes per candidate, and give either covered_by (an offered open match for every candidate) or correction.
For a unit issue, cite path IDs spanning at least two files and two changes. For separate groups and coupled units cite files on both the first and second sides.
For a gain-set issue, cite path IDs for two distinct files per cited change and cite at least two changes. Trace the same choice through unlike additions in the cited changes.
Use obligation to name the responsibilities and current interface. In next_edit describe the proposed interface, the specific cited edits it removes, and the callers and files that would still change to preserve required variation.
In cost include migration, new dependencies and what would cross the boundary.
A correction gives title, kind ("task" or "design"), change (scope and behaviour to preserve), acceptance (observable criterion), planning ("plan" or "direct" for a task, empty for design) and planning_reason (one line for direct, otherwise empty).
Use design for a changed requirement or mechanism, and direct only for work already at the plan's standard or needing no plan.
For a move or split request a design and give before and after examples in acceptance. The design decides ownership and the narrower interface. Its implementation separates the behaviour-preserving rearrangement from feature changes and names affected callers, observable contracts and regression cases.
If the correction touches ` + answers.KindlingPath + `, name that path in its title or change so it receives Kindling's ordinary priority.
Keep the rendered draft within 4000 characters including evidence. There is no scout or consolidation decision.`

func (r *Controller) brief(ctx context.Context, doc Document) (string, []spread.Evidence, error) {
	p := doc.Pending
	w, err := r.history.MeasurePinnedHistory(ctx, p.End, doc.Settings, doc.Paths)
	if err != nil {
		return "", nil, err
	}
	var selected []spread.Signal
	for _, c := range p.Selected {
		selected = append(selected, w.Observation(c.Key))
	}
	excerpts, err := w.Evidence(r.history.HistoryGit(ctx), selected)
	if err != nil {
		return "", nil, err
	}
	if summary, ok := doc.Summaries[p.End]; ok {
		summary.Omissions = omissions(excerpts)
		doc.Summaries[p.End] = summary
	}
	all, err := r.tracker.Items(ctx, time.Time{})
	if err != nil {
		return "", nil, err
	}
	corpus := spreadissue.Corpus(all, 0, r.trusts)
	scorer := issues.NewScorer(corpus)
	var b strings.Builder
	fmt.Fprintf(&b, "Window ending %s, %d changes, %d deferred candidates.\n", p.End, doc.Settings.Window, doc.Summaries[p.End].Deferred)
	var evidence []spread.Evidence
	for i, c := range selected {
		id := ID(c.Key)
		e := excerpts[i].Citations()
		e.ID, e.Measure = id, c.Key.Measure
		previous := doc.Dispositions[id].Disposition
		fmt.Fprintf(&b, "\nCandidate %d %s: %+v\nPrevious: {Judged:%+v Next:%+v EligibleSince:%d RetryAfter:%d Issue:%d Reason:%s}\n",
			i+1, id, windowDisplayKey(c.Key), previous.Judged, previous.Next, previous.EligibleSince, previous.RetryAfter, previous.Issue, Reason(previous.Reason))
		for _, change := range excerpts[i].Changes {
			fmt.Fprintf(&b, "Evidence %s: %s\n", change.ID, change.Commit)
		}
		data, _ := json.Marshal(excerpts[i])
		b.Write(data)
		b.WriteByte('\n')
		numbers := spread.CoverageMatches(scorer, corpus, c.Key.CoverageQuery(p.End), doc.relatedIssues(c.Key, p.End), issues.MatchFloor)
		spreadissue.WriteMatches(&b, corpus, numbers, &e, -1)
		evidence = append(evidence, e)
	}
	return b.String(), evidence, nil
}

func windowDisplayKey(key spread.Key) spread.Key {
	// Gain membership is displayed as paths in the evidence, not in the
	// storage key's encoding of member identities.
	key.Members = ""
	return key
}
