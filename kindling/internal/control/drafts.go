package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// attemptDrafts is the drafts of one author attempt, as the comment on its
// issue keeps them. Started is the attempt's Started, which keys the comment to
// the attempt's ledger entry.
type attemptDrafts struct {
	Started time.Time `json:"started"`
	Drafts  []draft   `json:"drafts"`
}

// renderDrafts renders the comment that keeps the drafts of an attempt of role.
func renderDrafts(role string, d attemptDrafts) (string, error) {
	marker, err := encodeMarker(kindDrafts, d)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling drafts** from the %s attempt of %s. Kindling files them once the pull request merges, then closes this issue.\n\n", role, d.Started.UTC().Format("2006-01-02 15:04"))
	if len(d.Drafts) == 0 {
		b.WriteString("The attempt creates no issues.\n")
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
func (s *Kindling) draftsInForce(comments []github.Comment, l Ledger) (*attemptDrafts, error) {
	a := l.lastDesigned()
	if a == nil {
		return nil, nil
	}
	all, err := findMarkers[attemptDrafts](comments, s.self, kindDrafts)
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

// followUpsInForce returns the follow-ups of an issue that is not a design, as
// the attempts Ledger.followUpAttempts names recorded them, joined in ledger
// order. An attempt whose comment is missing contributes none: an implementer
// may have had none, and posts no comment then.
func (s *Kindling) followUpsInForce(comments []github.Comment, l Ledger) ([]draft, error) {
	all, err := findMarkers[attemptDrafts](comments, s.self, kindDrafts)
	if err != nil {
		return nil, err
	}
	var sets [][]draft
	for _, a := range l.followUpAttempts() {
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].Started.Equal(a.Started) {
				sets = append(sets, all[i].Drafts)
				break
			}
		}
	}
	return joinDrafts(sets...), nil
}

// joinDrafts concatenates sets of drafts into one batch. The indexes of a draft
// count within its own set, so each is shifted by the length of what precedes
// the set.
func joinDrafts(sets ...[]draft) []draft {
	var out []draft
	for _, set := range sets {
		shift := len(out)
		for _, d := range set {
			d.After = slices.Clone(d.After)
			for i := range d.After {
				d.After[i] += shift
			}
			if d.ParentDraft != 0 {
				d.ParentDraft += shift
			}
			out = append(out, d)
		}
	}
	return out
}

// checkResultDrafts returns what an author must correct before its turn ends: a
// report when the drafts are more than limit, cannot be filed, reuse the key of
// a draft in kept or are too long for the comment that keeps them, and "" when
// they can be filed.
func (s *Kindling) checkResultDrafts(ctx context.Context, n int, role string, drafts []draft, limit int, kept []draft) (report string, err error) {
	refused := func(why string) string {
		return fmt.Sprintf("Your result's drafts cannot be filed: %s. Correct the drafts and end your turn with the result again.", why)
	}
	// A result with no drafts adds nothing, so a set already over the cap does
	// not refuse it.
	if len(drafts) > 0 && len(kept)+len(drafts) > limit {
		if len(kept) > 0 {
			return refused(fmt.Sprintf("%d in force and %d returned make %d drafts; the limit is %d for the whole set", len(kept), len(drafts), len(kept)+len(drafts), limit)), nil
		}
		return refused(fmt.Sprintf("%d drafts; the limit is %d", len(drafts), limit)), nil
	}
	if _, err := s.checkDrafts(ctx, n, drafts); err != nil {
		var r refusal
		if errors.As(err, &r) {
			return refused(r.Error()), nil
		}
		return "", err
	}
	if key, ok := reusedKey(drafts, kept); ok {
		return refused(fmt.Sprintf("draft %q reuses the key of a draft in force", key)), nil
	}
	comment, err := renderDrafts(role, attemptDrafts{Drafts: drafts})
	if err != nil {
		return "", err
	}
	if len(comment) > maxCommentBody {
		return fmt.Sprintf("Your result's drafts are %d characters once recorded, and at most %d fit in the comment that keeps the drafts. Shorten the bodies, then end your turn with the result again.", len(comment), maxCommentBody), nil
	}
	return "", nil
}

// fileMerged files the drafts of a merged pull request, then closes its issue,
// also when there is nothing to file. A design's drafts come from the design
// issue, which stays their source; any other issue's follow-ups, the author's and
// the last review of the merged head's, are filed as one batch from the pull
// request. Each step finds its own earlier effect: fileDrafts finds the
// issues by key and the parents and links by reading GitHub, the closing comment
// is found by its marker, closing a closed issue changes nothing, and a closed
// issue derives no further step.
func (s *Kindling) fileMerged(ctx context.Context, o observed) error {
	n := o.issue.Number
	source, drafts := o.pr.Number, o.mergedDrafts()
	note, what := fmt.Sprintf("_Filed by kindling from #%d, the pull request for #%d._", source, n), "The pull request"
	if o.design() {
		source = n
		note, what = fmt.Sprintf("_Filed by kindling from the design of #%d._", n), "The design"
	}
	stood, err := s.fileDrafts(ctx, source, n, note, drafts)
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
		fmt.Fprintf(&b, "%s merged in #%d and creates no issues.", what, o.pr.Number)
	} else {
		fmt.Fprintf(&b, "%s merged in #%d, and kindling filed the issues it creates:\n\n", what, o.pr.Number)
	}
	for i, st := range stood {
		fmt.Fprintf(&b, "- #%d %s", st.Issue.Number, neutralise(oneLine(st.Issue.Title, 200)))
		if st.Matched {
			fmt.Fprintf(&b, " (an existing issue stands for draft %q)", drafts[i].Key)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\n%s\n", marker)
	if err := s.gh.UpsertComment(ctx, n, s.self, markerPrefix(kindClosing), b.String()); err != nil {
		return err
	}
	s.log.Info("closing merged issue", "issue", n, "pr", o.pr.Number, "drafts", len(stood))
	return s.gh.CloseIssue(ctx, n)
}

// writeDrafts tells an attempt which drafts are in force and how its own
// relate to them: note says whether they replace these or join them. It writes
// nothing when none are in force.
func writeDrafts(b *strings.Builder, drafts []draft, note string) {
	if len(drafts) == 0 {
		return
	}
	text, _ := json.MarshalIndent(drafts, "", "  ")
	fmt.Fprintf(b, "\n## Drafts in force\n\n```json\n%s\n```\n\n%s\n", text, note)
}

const (
	replaceDraftsNote = "Your result's drafts replace these whole. Return each one that still applies, with its key unchanged."
	addDraftsNote     = "Your result's drafts are added to these. Do not repeat one, and do not reuse its key. The set in force and your drafts together may not exceed limits.author_followups."
	reviewDraftsNote  = "These are the author's follow-ups. Kindling files them when the pull request merges. Do not return one again as a follow-up finding, and do not reuse its key."
)

// reusedKey returns the key of the first draft that has the key of a draft in
// kept.
func reusedKey(drafts, kept []draft) (string, bool) {
	for _, d := range drafts {
		if slices.ContainsFunc(kept, func(k draft) bool { return k.Key == d.Key }) {
			return d.Key, true
		}
	}
	return "", false
}

// reviewFollowUps returns the drafts of the follow-up findings of the last
// review of the pull request's head, in finding order, and none when no review
// is of that head. An earlier head's review is not filed, because what it asked
// for may already be in the change.
func reviewFollowUps(o observed) []draft {
	for i := len(o.reviews) - 1; i >= 0; i-- {
		if o.reviews[i].Head == o.pr.Head.SHA {
			return followUpDrafts(o.reviews[i].Findings)
		}
	}
	return nil
}
