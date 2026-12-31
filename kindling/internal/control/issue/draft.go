package issue

import (
	"github.com/katl-dev/orchestrator/roles"
)

// Draft is one issue to file. It is also a designer's result item and what the
// store keeps for a designer attempt.
type Draft struct {
	Key            string   `json:"key"`                    // [a-z0-9]+(-[a-z0-9]+)*, at most 64 characters, unique in the batch
	Title          string   `json:"title"`                  // one line, not empty
	Body           string   `json:"body"`                   // not empty
	Kind           string   `json:"kind"`                   // task, design, spike or epic
	Areas          []string `json:"areas"`                  // each area/<name>
	Parent         int      `json:"parent"`                 // an open epic by number, or 0
	ParentDraft    int      `json:"parent_draft,omitempty"` // one-based index of an earlier draft of kind epic, or 0; not with Parent
	After          []int    `json:"after"`                  // one-based indexes of earlier drafts it waits on
	BlockedBy      []int    `json:"blocked_by"`             // prerequisites, open or closed as completed
	Blocks         []int    `json:"blocks"`                 // open issues that wait on it
	KindlingChange bool     `json:"kindling_change"`        // the draft describes a change that touches kindling/
	// Workflow is a task's intended operator workflow, rendered into the filed
	// body. omitempty keeps it out of drafts that cannot carry one.
	Workflow *roles.OperatorWorkflow `json:"workflow,omitempty"`
	// Defect is one of the defect constants, set only by triage. The json:"-"
	// tag keeps it out of a designer's result and out of the stored
	// Draft, so a designer's draft can never carry it.
	Defect    string `json:"-"`
	OriginKey string `json:"-"`
	// Generation is the origin generation of the issue filed for the draft; only
	// triage and closure set it, to the source's plus one.
	Generation int  `json:"-"`
	SplitDepth int  `json:"-"`
	Distinct   bool `json:"-"` // a split or closure draft requires its own issue
	// NoPlan files a task with labelNoPlan. Set when code files a task whose plan is already settled or unnecessary.
	NoPlan bool `json:"-"`
	// Only ReviewFollowUps attaches the stored finding to a filing draft.
	ReviewOrigin *ReviewFollowUpOrigin `json:"-"`
}

func (d Draft) FilingKey() string {
	if d.OriginKey != "" {
		return d.OriginKey
	}
	return d.Key
}

func (doc *Document) SetDuplicateDisplay(destination int, marker, body string) {
	for i := range doc.Duplicates {
		d := &doc.Duplicates[i]
		if d.Destination == destination && d.Marker == marker {
			if d.Body != body {
				d.Body, d.Pending = body, true
			}
			return
		}
	}
	doc.Duplicates = append(doc.Duplicates, Display{Destination: destination, Marker: marker, Body: body, Pending: true})
}

// The kinds of a Draft.
const (
	DraftTask   = "task"
	DraftDesign = "design"
	DraftSpike  = "spike"
	DraftEpic   = "epic"
)

const (
	// DoneWhenName names the section of an issue body that states when it is done.
	DoneWhenName    = "Done when"
	DoneWhenHeading = "**" + DoneWhenName + ":**"

	// MaxDraftBody leaves space for filing's note and origin marker on a
	// generated draft.
	MaxDraftBody = MaxCommentBody - 1024
)

const (
	DefectNone       = "none"        // the issue is not a fix for a defect in merged code
	DefectMerged     = "merged"      // the issue fixes a defect in merged code
	DefectFailsCheck = "fails_check" // a defect in merged code that fails a check on the default branch or the checks of several pull requests
)
