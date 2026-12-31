package issue

import (
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

// ReplacementBatch holds the immutable filing payload of an admitted decision
// and the checkpoints that keep its parts fenced until that decision completes.
type ReplacementBatch struct {
	Grant     time.Time                     `json:"grant"`
	Key       string                        `json:"key"`
	Scope     string                        `json:"scope"`
	Parent    int                           `json:"parent"`
	Milestone int                           `json:"milestone"`
	Origin    issues.FilingOrigin           `json:"origin"`
	Note      string                        `json:"note"`
	Parts     []ReplacementPart             `json:"parts"`
	Creates   map[string]github.KeyedCreate `json:"creates,omitempty"`
	Verified  []int                         `json:"verified,omitempty"`
	Done      bool                          `json:"done,omitempty"`
}

type ReplacementPart struct {
	Draft        Draft    `json:"draft"`
	Labels       []string `json:"labels"`
	Priority     string   `json:"priority"`
	PrioritySeen bool     `json:"priority_seen,omitempty"`
}

func (b *ReplacementBatch) Pending() bool { return b != nil && !b.Done }

func ReplacementPartKey(grant time.Time, slug string) string {
	return TriageDraftKey(grant) + "-part-" + slug
}

func (b *ReplacementBatch) Drafts() []Draft {
	drafts := make([]Draft, len(b.Parts))
	for k, part := range b.Parts {
		d := part.Draft
		d.OriginKey, d.Distinct = ReplacementPartKey(b.Grant, d.Key), true
		d.Generation, d.SplitDepth = b.Origin.Generation, b.Origin.SplitDepth
		d.Parent = b.Parent
		if k > 0 {
			d.After = []int{k}
		}
		drafts[k] = d
	}
	return drafts
}
