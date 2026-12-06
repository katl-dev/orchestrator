package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// designDrafts is the drafts of one designer attempt, as the comment on its
// design issue keeps them. Started is the attempt's Started, which keys the
// comment to the attempt's ledger entry.
type designDrafts struct {
	Started time.Time `json:"started"`
	Drafts  []draft   `json:"drafts"`
}

// renderDrafts renders the comment that keeps a designer attempt's drafts.
func renderDrafts(d designDrafts) (string, error) {
	marker, err := encodeMarker(kindDrafts, d)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling drafts** from the designer attempt of %s. Kindling files them once the design merges, then closes this issue.\n\n", d.Started.UTC().Format("2006-01-02 15:04"))
	if len(d.Drafts) == 0 {
		b.WriteString("The design creates no issues.\n")
	}
	for i, dr := range d.Drafts {
		fmt.Fprintf(&b, "%d. %s: %s\n", i+1, neutralise(dr.Kind), neutralise(oneLine(dr.Title, 200)))
	}
	fmt.Fprintf(&b, "\n%s\n", marker)
	return b.String(), nil
}

// draftsInForce returns the drafts the design's latest designer attempt that
// pushed a head recorded, or nil when there is no such attempt or its comment is
// missing.
func (s *Kindling) draftsInForce(comments []github.Comment, l Ledger) (*designDrafts, error) {
	a := l.lastDesigned()
	if a == nil {
		return nil, nil
	}
	all, err := findMarkers[designDrafts](comments, s.self, kindDrafts)
	if err != nil {
		return nil, err
	}
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Started.Equal(a.Started) {
			return &all[i], nil
		}
	}
	return nil, nil
}

// checkResultDrafts returns what the designer must correct before its turn
// ends: a report when the drafts cannot be filed, or are too long for the
// comment that keeps them, and "" when they can be filed.
func (s *Kindling) checkResultDrafts(ctx context.Context, n int, drafts []draft) (report string, err error) {
	if _, err := s.checkDrafts(ctx, n, drafts); err != nil {
		var r refusal
		if errors.As(err, &r) {
			return fmt.Sprintf("Your result's drafts cannot be filed: %s. Correct the drafts and end your turn with the result again.", r), nil
		}
		return "", err
	}
	comment, err := renderDrafts(designDrafts{Drafts: drafts})
	if err != nil {
		return "", err
	}
	if len(comment) > maxCommentBody {
		return fmt.Sprintf("Your result's drafts are %d characters once recorded, and at most %d fit in the comment that keeps the drafts. Shorten the bodies, then end your turn with the result again.", len(comment), maxCommentBody), nil
	}
	return "", nil
}

// fileDesign files the drafts of a merged design, then closes its issue. Each
// step finds its own earlier effect: fileDrafts finds the issues by key and the
// parents and links by reading GitHub, the closing comment is found by its
// marker, closing a closed issue changes nothing, and a closed issue derives no
// further step.
func (s *Kindling) fileDesign(ctx context.Context, o observed) error {
	n := o.issue.Number
	stood, err := s.fileDrafts(ctx, n, fmt.Sprintf("_Filed by kindling from the design of #%d._", n), o.drafts.Drafts)
	var r refusal
	if errors.As(err, &r) {
		return s.handOver(ctx, o, fixedStatement(causeDrafts, r.Error()))
	} else if err != nil {
		return err
	}

	marker, err := encodeMarker(kindClosing, Closing{})
	if err != nil {
		return err
	}
	var b strings.Builder
	if len(stood) == 0 {
		fmt.Fprintf(&b, "The design merged in #%d and creates no issues.", o.pr.Number)
	} else {
		fmt.Fprintf(&b, "The design merged in #%d, and kindling filed the issues it creates:\n\n", o.pr.Number)
	}
	for i, st := range stood {
		fmt.Fprintf(&b, "- #%d %s", st.Issue.Number, neutralise(oneLine(st.Issue.Title, 200)))
		if st.Matched {
			fmt.Fprintf(&b, " (an existing issue stands for draft %q)", o.drafts.Drafts[i].Key)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\n%s\n", marker)
	if err := s.gh.UpsertComment(ctx, n, s.self, markerPrefix(kindClosing), b.String()); err != nil {
		return err
	}
	s.log.Info("closing design", "issue", n, "drafts", len(stood))
	return s.gh.CloseIssue(ctx, n)
}

// writeDrafts tells a designer attempt which drafts its result replaces.
func writeDrafts(b *strings.Builder, d *designDrafts) {
	if d == nil {
		return
	}
	text, _ := json.MarshalIndent(d.Drafts, "", "  ")
	fmt.Fprintf(b, "\n## Drafts in force\n\n```json\n%s\n```\n\nYour result's drafts replace these whole. Return each one that still applies, with its key unchanged.\n", text)
}
