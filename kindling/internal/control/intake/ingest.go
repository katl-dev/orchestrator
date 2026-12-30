package intake

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Intake) hasIngestKind(i github.Issue) bool {
	cfg := s.d.Config().Issues
	labels := slices.Concat([]string{issue.LabelTask, issue.LabelEpic, cfg.DesignLabel, cfg.DesignKind, cfg.SpikeLabel}, cfg.Labels)
	return issue.IsEpic(i) || slices.ContainsFunc(labels, i.HasLabel)
}

// AwaitsKind reports whether i was opened by hand and has no kind yet, so
// Ingest has still to admit it.
func (s *Intake) AwaitsKind(i github.Issue) bool {
	return s.handOpened(i) && !s.hasIngestKind(i)
}

func (s *Intake) handOpened(i github.Issue) bool {
	if i.User.Login == s.d.Self() {
		return false
	}
	o, err := issue.OriginOf(i, s.d.Trusts)
	return err == nil && o == nil
}

// Ingest precedes selection and admits hand-opened tasks in issue order.
func (s *Intake) Ingest(ctx context.Context) {
	now := time.Now()
	// Items' since filters by update time, which would omit older open issues.
	// filing.Comparable restricts the closed part of this complete listing.
	all, err := s.d.GitHub.Items(ctx, time.Time{})
	if err != nil {
		s.d.Log.Error("list issues for intake", "err", err)
		return
	}
	known := map[int]github.Issue{}
	candidates := map[int]*issue.Ingestion{}
	for _, i := range all {
		if i.PullRequest != nil {
			continue
		}
		// Admission limits which issues we ingest. The duplicate corpus
		// also includes trusted issues being worked outside kindling.
		known[i.Number] = i
		if !s.d.Selects(i) || !s.handOpened(i) {
			continue
		}
		if i.State != "open" && !i.HasLabel(issue.LabelDuplicate) {
			continue
		}
		doc, err := s.d.Store.Load(i.Number)
		if err != nil {
			s.d.Log.Error("read intake", "issue", i.Number, "err", err)
			continue
		}
		state := doc.Ingest
		if state != nil && state.Done {
			continue
		}
		if i.State != "open" {
			// A close whose response was lost is observed in the next listing.
			if state != nil && state.Matched > 0 {
				if err := s.finishIngest(i.Number); err != nil {
					s.d.Log.Error("finish intake", "issue", i.Number, "err", err)
				}
			}
			continue
		}
		if state == nil || state.Matched == -1 {
			if s.hasIngestKind(i) {
				continue
			}
			if state == nil {
				state = &issue.Ingestion{Matched: -1}
			}
		}
		candidates[i.Number] = state
	}

	for _, n := range slices.Sorted(maps.Keys(candidates)) {
		i, state := known[n], candidates[n]
		// Leave later candidates out of the corpus until their turn, so
		// neither of two new duplicates can close the earlier one.
		corpus := map[int]github.Issue{}
		parent := s.d.GitHub.ParentOf(i)
		for m, other := range known {
			if _, pending := candidates[m]; pending && m > n {
				continue
			}
			if s.d.Corpus.Comparable(other, issue.Draft{Kind: issue.DraftTask}, n, n, parent, now) {
				corpus[m] = other
			}
		}
		if err := s.ingestIssue(ctx, i, state, corpus, parent); err != nil {
			s.d.Log.Error("ingest issue", "issue", n, "err", err)
		}
		if state.Matched != 0 {
			// Only a task decided distinct can stand for a later candidate.
			// Issues awaiting criteria and duplicates awaiting closure
			// must not suppress work that can be selected.
			delete(known, n)
		}
	}
}

func (s *Intake) ingestIssue(ctx context.Context, i github.Issue, state *issue.Ingestion, corpus map[int]github.Issue, parent int) error {
	n := i.Number
	if state.Matched == -1 {
		if !issues.HasSection(issue.StripMarkers(i.Body), issue.DoneWhenName) {
			if state.Asked != nil {
				return s.d.Publish(ctx, n)
			}
			const request = "Please add a `## Done when` section describing how to verify the work. Kindling will pick up the issue when it is present."
			return s.d.Record(ctx, n, func(doc *issue.Document) {
				if doc.Ingest == nil {
					doc.Ingest = &issue.Ingestion{Matched: -1}
				}
				issue.SetDisplay(&doc.Ingest.Asked, n, issue.KeyMarker(issue.KindIngest, "done-when"), request)
			})
		}
		matched, ok := filing.Duplicate(filing.Text(i), corpus, func(m int) bool {
			return parent != 0 && s.d.GitHub.ParentOf(corpus[m]) == parent
		})
		state.Matched = 0
		if ok && matched.State == "open" {
			state.Matched = matched.Number
		}
		if err := s.d.Store.Edit(n, func(doc *issue.Document) {
			doc.Ingest = state
		}); err != nil {
			return err
		}
	}
	labels := slices.Concat([]string{issue.LabelTask}, s.d.Config().Issues.Labels)
	if state.Matched > 0 {
		if err := s.ingestDuplicate(ctx, i, state.Matched); err != nil {
			return err
		}
		labels = []string{issue.LabelDuplicate}
	}
	// Membership detects a repeated label write, including one whose response
	// was lost. A checkpointed decision resumes even after a kind was added.
	for _, l := range labels {
		if !i.HasLabel(l) {
			if err := s.d.GitHub.AddLabel(ctx, n, l); err != nil {
				return err
			}
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
	}
	if state.Matched > 0 {
		// Only open issues reach this step; a repeated pass observes closure.
		if err := s.d.GitHub.CloseObsoleteIssue(ctx, n); err != nil {
			return err
		}
	}
	return s.finishIngest(n)
}

func (s *Intake) finishIngest(n int) error {
	return s.d.Store.Edit(n, func(doc *issue.Document) { doc.Ingest.Done = true })
}

func (s *Intake) ingestDuplicate(ctx context.Context, i github.Issue, matched int) error {
	// The source number makes the display on the matched issue unique. The
	// store and publisher detect repeats using destination and marker.
	marker := issue.KeyMarker(issue.KindIngest, fmt.Sprintf("duplicate-%d", i.Number))
	body := fmt.Sprintf("**#%d repeats this issue:** %s\n\n%s", i.Number, issue.Neutralise(ledger.OneLine(i.Title, 200)), issue.Neutralise(issue.DoneWhen(issue.StripMarkers(i.Body))))
	return s.d.Record(ctx, i.Number, func(doc *issue.Document) {
		doc.SetDuplicateDisplay(matched, marker, body)
		doc.SetDuplicateDisplay(i.Number, marker, fmt.Sprintf("Kindling found this issue repeats #%d.", matched))
	})
}
