package issue

import (
	"fmt"

	"github.com/katl-dev/orchestrator/issues"
)

type EpicPlacement struct {
	Key     string `json:"key"`
	Child   int    `json:"child"`
	Parent  int    `json:"parent"`
	Matched bool   `json:"matched,omitempty"`
}

// EpicSplit is the reservation and the immutable grouping request. Once a
// plan starts applying, its origin keys and bindings survive every retry.
type EpicSplit struct {
	Source      int                  `json:"source"`
	Batch       string               `json:"batch"`
	Key         string               `json:"key"`
	Epic        int                  `json:"epic"`
	Placements  []EpicPlacement      `json:"placements"`
	Snapshot    issues.SplitSnapshot `json:"snapshot"`
	Brief       string               `json:"brief"`
	Groups      []issues.SplitGroup  `json:"groups,omitempty"`
	Plan        issues.SplitPlan     `json:"plan"`
	Failure     string               `json:"failure,omitempty"`
	Applying    bool                 `json:"applying,omitempty"`
	Refused     bool                 `json:"refused,omitempty"`
	Refusals    int                  `json:"refusals,omitempty"`
	LastRefusal string               `json:"last_refusal,omitempty"`
	Numbers     map[string]int       `json:"numbers"`
	Moved       []int                `json:"moved,omitempty"`
	Attached    []int                `json:"attached,omitempty"`
}

// ArchiveEpicSplit clears the reservation and preserves the split's bindings.
func (d *Document) ArchiveEpicSplit(refused bool) {
	d.EpicSplit.Refused = refused
	d.CompletedEpicSplits = append(d.CompletedEpicSplits, *d.EpicSplit)
	d.EpicSplit = nil
}

func (p *EpicSplit) GroupKey(group string) string {
	return fmt.Sprintf("epic-split:%d:%s:%s", p.Epic, p.Key, group)
}

// BelongsTo reports whether there is a request and it was staged for the named
// filing batch.
func (p *EpicSplit) BelongsTo(source int, batch string) bool {
	return p != nil && p.Source == source && p.Batch == batch
}

// RefusedAgain reports whether filing has refused the split that source asked
// for more than once, which leaves no further retry.
func (p *EpicSplit) RefusedAgain(source int) bool {
	return p != nil && p.Source == source && p.Refusals >= 2
}
