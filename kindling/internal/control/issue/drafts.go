package issue

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// AttemptDrafts holds the drafts of one author attempt, identified by Started.
type AttemptDrafts struct {
	Started time.Time `json:"started"`
	Drafts  DraftSet  `json:"drafts"`
}

// DraftSet reads both current results and draft sets kept by older builds.
// Their one-based indexes belong to the original set, so dropping a retired
// task must also translate references before the set is joined or filed.
type DraftSet []Draft

type StoredDraft struct {
	Draft
	Retired bool `json:"accepts"`
}

func (ds *DraftSet) UnmarshalJSON(data []byte) error {
	var stored []StoredDraft
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	positions := make([]int, len(stored)+1)
	var surviving DraftSet
	if stored != nil {
		surviving = make(DraftSet, 0, len(stored))
	}
	for i, entry := range stored {
		if !entry.Retired {
			surviving = append(surviving, entry.Draft)
			positions[i+1] = len(surviving)
		}
	}
	if len(surviving) != len(stored) {
		for i := range surviving {
			d := &surviving[i]
			if d.ParentDraft != 0 {
				if d.ParentDraft < 0 || d.ParentDraft >= len(positions) || positions[d.ParentDraft] == 0 {
					return fmt.Errorf("draft %q names a missing parent draft", d.Key)
				}
				d.ParentDraft = positions[d.ParentDraft]
			}
			after := d.After[:0]
			for _, p := range d.After {
				if p < 1 || p >= len(positions) {
					return fmt.Errorf("draft %q names a missing prerequisite draft", d.Key)
				}
				if positions[p] != 0 {
					after = append(after, positions[p])
				}
			}
			d.After = after
		}
	}
	*ds = surviving
	return nil
}

func RenderDrafts(role string, d AttemptDrafts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling drafts** from the %s attempt of %s. Kindling files the drafts of the merged change before closing this issue.\n\n", role, d.Started.UTC().Format("2006-01-02 15:04"))
	if len(d.Drafts) == 0 {
		b.WriteString("The attempt creates no issues.\n")
	}
	for i, dr := range d.Drafts {
		fmt.Fprintf(&b, "### %d. %s\n\n%s (key %s)\n\n", i+1,
			Neutralise(dr.Title), Neutralise(dr.Kind), Neutralise(dr.Key))
		if dr.Workflow != nil {
			// Keep the workflow outside any Markdown fence the body leaves open.
			b.WriteString(dr.Workflow.Markdown())
		}
		fmt.Fprintf(&b, "%s\n\n", Neutralise(dr.Body))
		if len(dr.Areas) != 0 {
			fmt.Fprintf(&b, "- Areas: %s\n", Neutralise(strings.Join(dr.Areas, ", ")))
		}
		if dr.Parent != 0 {
			fmt.Fprintf(&b, "- Parent: #%d\n", dr.Parent)
		}
		if dr.ParentDraft != 0 {
			fmt.Fprintf(&b, "- Parent draft: %d\n", dr.ParentDraft)
		}
		if len(dr.After) != 0 {
			fmt.Fprintf(&b, "- After drafts: %v\n", dr.After)
		}
		if len(dr.BlockedBy) != 0 {
			fmt.Fprintf(&b, "- Blocked by issues: %v\n", dr.BlockedBy)
		}
		if len(dr.Blocks) != 0 {
			fmt.Fprintf(&b, "- Blocks issues: %v\n", dr.Blocks)
		}
		if dr.KindlingChange {
			b.WriteString("- Changes Kindling\n")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (d Document) DraftsFor(started time.Time) *AttemptDrafts {
	for i := len(d.Drafts) - 1; i >= 0; i-- {
		if d.Drafts[i].Value.Started.Equal(started) {
			return &d.Drafts[i].Value
		}
	}
	return nil
}

func (d Document) DraftsInForce() *AttemptDrafts {
	if a := d.Ledger.LastDesigned(); a != nil {
		return d.DraftsFor(a.Started)
	}
	return nil
}

// Follow-ups are joined in ledger order. An attempt with no draft record
// contributes none.
func (d Document) FollowUpsInForce() []Draft {
	var sets [][]Draft
	for _, a := range d.Ledger.FollowUpAttempts() {
		if found := d.DraftsFor(a.Started); found != nil {
			sets = append(sets, found.Drafts)
		}
	}
	return JoinDrafts(sets...)
}

// MergedAuthorDrafts selects the change that reached the merged source head.
func (d Document) MergedAuthorDrafts(head, role string) (design *AttemptDrafts, followUps, unassigned []Draft) {
	author, rewrites := d.Ledger.Authorship(head, role, true)
	if author == nil {
		if role == config.RoleDesigner {
			return nil, nil, nil
		}
		for _, a := range d.Ledger.AfterCompletion() {
			if ledger.Authored(a, role) || a.Role == config.RoleFixer {
				if found := d.DraftsFor(a.Started); found != nil {
					unassigned = append(unassigned, found.Drafts...)
				}
			}
		}
		return nil, nil, unassigned
	}
	found := d.DraftsFor(author.Started)
	if role == config.RoleDesigner {
		return found, nil, nil
	}
	var sets [][]Draft
	if found != nil {
		sets = append(sets, found.Drafts)
	}
	for _, a := range rewrites {
		if a.Role == config.RoleFixer {
			if found := d.DraftsFor(a.Started); found != nil {
				sets = append(sets, found.Drafts)
			}
		}
	}
	return nil, JoinDrafts(sets...), nil
}

// JoinDrafts concatenates sets of drafts into one batch. The indexes of a draft
// count within its own set, so each is shifted by the length of what precedes
// the set.
func JoinDrafts(sets ...[]Draft) []Draft {
	var out []Draft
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

// WriteDrafts tells an attempt which drafts are in force and how its own
// relate to them: note says whether they replace these or join them. It writes
// nothing when none are in force.
func WriteDrafts(b *strings.Builder, drafts []Draft, note string) {
	if len(drafts) == 0 {
		return
	}
	text, _ := json.MarshalIndent(drafts, "", "  ")
	fmt.Fprintf(b, "\n## Drafts in force\n\n```json\n%s\n```\n\n%s\n", text, note)
}
