package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/spread"
)

// mergedFilingRefusal uses the ordinary hold path once. After its release a
// second refusal records the terminal outcome for this merged head, leaving
// the source open for manual resolution.
func (s *Kindling) mergedFilingRefusal(ctx context.Context, o observed, r filing.Refusal, hold func(ledger.Statement) error) error {
	if o.Ledger.ReleasedFilingHold(o.PR.Head.SHA) {
		return s.appendAttempt(ctx, nil, o.Issue.Number, ledger.Attempt{
			Role: ledger.RoleKindling, Outcome: ledger.OutcomeFilingRefused, Head: o.PR.Head.SHA,
			Started: time.Now(), Detail: r.Error(),
		})
	}
	return hold(fixedStatement(ledger.CauseDrafts, r.Error()))
}

// fileMerged files the drafts of a merged pull request, then closes its issue,
// also when there is nothing to file. A design's drafts come from the design
// issue, which stays their source. On other issues, the author and review
// follow-ups are filed as one batch from the pull request. Each step finds its
// own earlier effect: filing finds the issues by key and the parents and
// links by reading GitHub, the closing comment is found by its marker, and a
// recorded completion ends filing for this merge.
func (s *Kindling) fileMerged(ctx context.Context, o observed, hold func(ledger.Statement) error) error {
	n := o.Issue.Number
	source, drafts := o.PR.Number, o.mergedDrafts()
	note, what := fmt.Sprintf("_Filed by kindling from #%d, the pull request for #%d._", source, n), "The pull request"
	if o.Design() {
		source = n
		note, what = fmt.Sprintf("_Filed by kindling from the design of #%d._", n), "The design"
		// The designer drafts each task to a plan's standard.
		drafts = slices.Clone(drafts)
		for i := range drafts {
			drafts[i].NoPlan = true
		}
	}
	var hooks []filing.Hooks
	if slices.ContainsFunc(drafts, func(d issue.Draft) bool { return d.ReviewOrigin != nil }) {
		hooks = append(hooks, filing.Hooks{Verify: func(stood []filing.Standing) error {
			return s.filer.RecordFollowUps(n, source, drafts, stood)
		}})
	}
	stood, err := s.filer.File(ctx, source, n, note, drafts, hooks...)
	var r filing.Refusal
	if errors.As(err, &r) {
		return s.mergedFilingRefusal(ctx, o, r, hold)
	} else if err != nil {
		return err
	}

	// Record the squash evidence for the window, and bind spread answers
	// covered by existing work or duplicate drafts to their standing issues.
	// Assignment by PR and correction key makes the recording safe to repeat.
	var spreadCoverage []string
	if o.spreadMerged != nil {
		if err := s.store.Edit(n, func(doc *issue.Document) {
			if doc.SpreadMerges == nil {
				doc.SpreadMerges = map[int]issue.SpreadMerge{}
			}
			merged := *o.spreadMerged
			merged.Cohorts = doc.SpreadMerges[o.PR.Number].Cohorts
			if len(o.spreadBindings) == 0 {
				doc.SpreadMerges[o.PR.Number] = merged
				return
			}
			if doc.Filed == nil {
				doc.Filed = map[int]map[string]int{}
			}
			if doc.Filed[source] == nil {
				doc.Filed[source] = map[string]int{}
			}
			if doc.SpreadPaths == nil {
				doc.SpreadPaths = map[int]map[string][]string{}
			}
			if doc.SpreadPaths[source] == nil {
				doc.SpreadPaths[source] = map[string][]string{}
			}
			for _, binding := range o.spreadBindings {
				number := binding.Issue
				if binding.DuplicateKey != "" {
					number = doc.Filed[source][binding.DuplicateKey]
				}
				covered := number > 0
				if number == 0 {
					number = doc.Filed[source][binding.Key]
				}
				if number > 0 {
					doc.Filed[source][binding.Key] = number
					doc.SpreadPaths[source][binding.Key] = binding.Paths
					if merged.Cohorts == nil {
						merged.Cohorts = map[string][]spread.HeadIdentity{}
					}
					merged.Cohorts[binding.Key] = binding.Cohort
					if covered {
						spreadCoverage = append(spreadCoverage, fmt.Sprintf("- Spread correction %s is covered by #%d.", binding.Key, number))
					}
				}
			}
			doc.SpreadMerges[o.PR.Number] = merged
		}); err != nil {
			return err
		}
	}

	if len(o.unassignedDrafts) > 0 && !slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Outcome == ledger.OutcomeReleased && a.Head == o.PR.Head.SHA
	}) {
		var facts strings.Builder
		fmt.Fprintf(&facts, "No recorded author wrote the merged head %s. These drafts may still need filing:\n", issue.ShortSHA(o.PR.Head.SHA))
		for _, d := range o.unassignedDrafts {
			fmt.Fprintf(&facts, "\n- %s (key %s)", d.Title, d.Key)
		}
		return hold(fixedStatement(ledger.CauseUnassignedDrafts, facts.String()))
	}

	var b strings.Builder
	if len(stood) == 0 {
		fmt.Fprintf(&b, "%s merged in #%d and creates no issues.", what, o.PR.Number)
	} else {
		fmt.Fprintf(&b, "%s merged in #%d, and kindling filed the issues it creates:\n\n", what, o.PR.Number)
	}
	for i, st := range stood {
		fmt.Fprintf(&b, "- #%d %s", st.Issue.Number, issue.Neutralise(ledger.OneLine(st.Issue.Title, 200)))
		if st.Matched {
			fmt.Fprintf(&b, " (an existing issue stands for draft %q)", drafts[i].Key)
		}
		b.WriteString("\n")
	}
	for _, coverage := range spreadCoverage {
		fmt.Fprintf(&b, "\n%s", coverage)
	}
	for _, unfiled := range o.spreadUnfiled {
		fmt.Fprintf(&b, "\n- Spread correction unfiled (%s).", unfiled)
	}
	if err := s.publishClosing(ctx, n, b.String(), nil, &ledger.Completion{PR: o.PR.Number}); err != nil {
		return err
	}
	s.log.Info("closing merged issue", "issue", n, "pr", o.PR.Number, "drafts", len(stood))
	return s.closeCompletedIssue(ctx, n)
}
