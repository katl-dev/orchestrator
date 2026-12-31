package issue

import (
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Origin marks an issue kindling filed, and identifies the draft it was filed
// for: the issue or pull request the draft came from, and the key its drafting
// role gave it. Triage once wrote Started in place of a key; DraftKey derives
// the key from it.
type Origin struct {
	For     int       `json:"for"`
	Key     string    `json:"key,omitempty"`
	Started time.Time `json:"started,omitzero"`
	// Generation counts the triage filings in the chain that produced the
	// issue. Markers written before it existed lack it; see ChainGeneration.
	Generation int  `json:"generation,omitempty"`
	SplitDepth int  `json:"split_depth,omitempty"`
	Terminal   bool `json:"terminal,omitempty"`
}

// ChainGeneration returns the number of triage filings in the chain that
// produced the issue. A marker without one whose key triage derived from
// Started was filed by triage, so it counts as the first.
func (o Origin) ChainGeneration() int {
	if o.Generation == 0 && strings.HasPrefix(o.DraftKey(), "triage-") && o.SplitDepth == 0 {
		return 1
	}
	return o.Generation
}

// ChainOrigin gives the bounds to inherit from this issue.
func (o Origin) ChainOrigin() issues.FilingOrigin {
	depth := o.SplitDepth
	if o.Terminal {
		depth = issues.MaxSplitDepth
	}
	return issues.FilingOrigin{Generation: o.ChainGeneration(), SplitDepth: depth}
}

// DraftKey is the key of the draft the issue was filed for.
func (o Origin) DraftKey() string {
	if o.Key != "" {
		return o.Key
	}
	return TriageDraftKey(o.Started)
}

// OriginOf returns the origin of an issue kindling opened, or nil.
func OriginOf(i github.Issue, trusted func(login string) bool) (*Origin, error) {
	return FindMarker[Origin]([]github.Comment{{User: i.User, Body: i.Body}}, trusted, KindOrigin)
}
