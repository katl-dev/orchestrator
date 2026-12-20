package control

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// ingestion checkpoints the match before publishing comments or applying
// labels. Matched is -1 until decided, 0 for distinct, or the duplicate's
// issue number.
type ingestion struct {
	Asked   *display `json:"asked,omitempty"`
	Matched int      `json:"matched"`
	Done    bool     `json:"done,omitempty"`
}

func (s *Kindling) hasIngestKind(i github.Issue) bool {
	cfg := s.config().Issues
	labels := slices.Concat([]string{labelTask, labelEpic, cfg.DesignLabel, cfg.DesignKind, cfg.SpikeLabel}, cfg.Labels)
	return isEpic(i) || slices.ContainsFunc(labels, i.HasLabel)
}

func (s *Kindling) handOpened(i github.Issue) bool {
	if i.User.Login == s.self {
		return false
	}
	o, err := s.originOf(i)
	return err == nil && o == nil
}

// ingest precedes selection and admits hand-opened tasks in issue order.
func (s *Kindling) ingest(ctx context.Context) {
	now := time.Now()
	// Items' since filters by update time, which would omit older open issues.
	// comparableTo restricts the closed part of this complete listing.
	all, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		s.log.Error("list issues for intake", "err", err)
		return
	}
	known := map[int]github.Issue{}
	candidates := map[int]*ingestion{}
	for _, i := range all {
		if i.PullRequest != nil {
			continue
		}
		// Admission limits which issues we ingest. The duplicate corpus
		// also includes trusted issues being worked outside kindling.
		known[i.Number] = i
		if _, out := s.inadmissible(i); out || !s.handOpened(i) {
			continue
		}
		if i.State != "open" && !i.HasLabel(labelDuplicate) {
			continue
		}
		doc, err := s.store.load(i.Number)
		if err != nil {
			s.log.Error("read intake", "issue", i.Number, "err", err)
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
					s.log.Error("finish intake", "issue", i.Number, "err", err)
				}
			}
			continue
		}
		if state == nil || state.Matched == -1 {
			if s.hasIngestKind(i) {
				continue
			}
			if state == nil {
				state = &ingestion{Matched: -1}
			}
		}
		candidates[i.Number] = state
	}

	for _, n := range slices.Sorted(maps.Keys(candidates)) {
		i, state := known[n], candidates[n]
		// Leave later candidates out of the corpus until their turn, so
		// neither of two new duplicates can close the earlier one.
		corpus := map[int]github.Issue{}
		parent := s.gh.ParentOf(i)
		for m, other := range known {
			if _, pending := candidates[m]; pending && m > n {
				continue
			}
			if s.comparableTo(other, draft{Kind: draftTask}, n, n, parent, now) {
				corpus[m] = other
			}
		}
		if err := s.ingestIssue(ctx, i, state, corpus, parent); err != nil {
			s.log.Error("ingest issue", "issue", n, "err", err)
		}
		if state.Matched != 0 {
			// Only a task decided distinct can stand for a later candidate.
			// Issues awaiting criteria and duplicates awaiting closure
			// must not suppress work that can be selected.
			delete(known, n)
		}
	}
}

func (s *Kindling) ingestIssue(ctx context.Context, i github.Issue, state *ingestion, corpus map[int]github.Issue, parent int) error {
	n := i.Number
	if state.Matched == -1 {
		if !issues.HasSection(stripMarkers(i.Body), doneWhenName) {
			if state.Asked != nil {
				return s.publishPending(ctx, n)
			}
			const request = "Please add a `## Done when` section describing how to verify the work. Kindling will pick up the issue when it is present."
			return s.recordDisplay(ctx, n, func(doc *issueDocument) {
				if doc.Ingest == nil {
					doc.Ingest = &ingestion{Matched: -1}
				}
				setDisplay(&doc.Ingest.Asked, n, keyMarker(kindIngest, "done-when"), request)
			})
		}
		matched, ok := duplicateIssue(issueText(i), corpus, func(m int) bool {
			return parent != 0 && s.gh.ParentOf(corpus[m]) == parent
		})
		state.Matched = 0
		if ok && matched.State == "open" {
			state.Matched = matched.Number
		}
		if err := s.store.edit(n, func(doc *issueDocument) {
			doc.Ingest = state
		}); err != nil {
			return err
		}
	}
	labels := slices.Concat([]string{labelTask}, s.config().Issues.Labels)
	if state.Matched > 0 {
		if err := s.ingestDuplicate(ctx, i, state.Matched); err != nil {
			return err
		}
		labels = []string{labelDuplicate}
	}
	// Membership detects a repeated label write, including one whose response
	// was lost. A checkpointed decision resumes even after a kind was added.
	for _, l := range labels {
		if !i.HasLabel(l) {
			if err := s.gh.AddLabel(ctx, n, l); err != nil {
				return err
			}
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
	}
	if state.Matched > 0 {
		// Only open issues reach this step; a repeated pass observes closure.
		if err := s.gh.CloseObsoleteIssue(ctx, n); err != nil {
			return err
		}
	}
	return s.finishIngest(n)
}

func (s *Kindling) finishIngest(n int) error {
	return s.store.edit(n, func(doc *issueDocument) { doc.Ingest.Done = true })
}

func (s *Kindling) ingestDuplicate(ctx context.Context, i github.Issue, matched int) error {
	// The source number makes the display on the matched issue unique. The
	// store and publisher detect repeats using destination and marker.
	marker := keyMarker(kindIngest, fmt.Sprintf("duplicate-%d", i.Number))
	body := fmt.Sprintf("**#%d repeats this issue:** %s\n\n%s", i.Number, neutralise(oneLine(i.Title, 200)), neutralise(doneWhen(stripMarkers(i.Body))))
	return s.recordDisplay(ctx, i.Number, func(doc *issueDocument) {
		doc.setDuplicateDisplay(matched, marker, body)
		doc.setDuplicateDisplay(i.Number, marker, fmt.Sprintf("Kindling found this issue repeats #%d.", matched))
	})
}
