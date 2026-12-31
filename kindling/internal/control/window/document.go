package window

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// The states of a Correction.
const (
	CorrectionOpen            = "open"
	CorrectionAwaitingHistory = "waiting for default-branch history"
	CorrectionFilling         = "filling"
	CorrectionMissing         = "missing evidence"
	CorrectionUnmatched       = "closed without correction"
	CorrectionCompared        = "compared"
)

// Correction is the persisted observation of one standing issue and
// original finding. A terminal comparison is written once for that binding.
type Correction struct {
	Issue, SourcePR     int
	Finding             spread.Finding
	State, Detail       string
	Tasks, PullRequests []int
	First, Last         string
	Have, Want          int
	Result              *spread.Comparison
	UnseenMerges        []string `json:",omitempty"`
	DesignPR            int      `json:",omitempty"`
	OpenTasks           []int    `json:",omitempty"`
	UnfiledTasks        int      `json:",omitempty"`
}

// Settled reports that the correction will not be observed again.
func (c Correction) Settled() bool {
	return c.State == CorrectionCompared || c.State == CorrectionMissing || c.State == CorrectionUnmatched
}

// CorrectionID names the correction of a candidate the window ending at end
// judged.
func CorrectionID(end, key string) string { return "window:" + end + ":" + key }

// A comparison or a terminal evidence gap releases the key for the next
// evaluation. An unmatched close can apply its revisit level immediately.
func (d *Document) settleCorrections(afterSelection bool) {
	for id, k := range d.Dispositions {
		if k.Issue == 0 || !k.Key.Active() {
			continue
		}
		c, ok := d.Corrections[k.Correction]
		if !ok || !c.Settled() {
			continue
		}
		if !afterSelection && c.State != CorrectionUnmatched {
			continue
		}
		if c.State == CorrectionUnmatched {
			k.Judge(k.Judged, d.Settings, c.Detail)
		} else {
			k.Disposition = spread.Disposition{}
		}
		k.Correction = ""
		d.Dispositions[id] = k
	}
}

// Document is the repository's one stored spread record.
type Document struct {
	Cursor                    string
	Sequence                  int
	Settings                  spread.Settings
	Paths                     config.Architecture
	Dispositions              map[string]Tracked
	Pending                   *Review
	Summaries                 map[string]Summary
	Filed                     map[string]int
	Corrections               map[string]Correction `json:",omitempty"`
	ImportedWindowCorrections bool                  `json:",omitempty"`
	CheckLegacyPaths          bool                  `json:",omitempty"`
}

// Tracked is what the document holds for one key.
type Tracked struct {
	Key spread.Key // names are relative to the document's cursor
	spread.Disposition
	Correction string `json:",omitempty"`
	// Related holds the successors of the key's split names, as evidence.
	Related []spread.Name `json:",omitempty"`
}

// Summary is what one window measured and how its review ended.
type Summary struct {
	Sequence     int
	Settings     spread.Settings
	Paths        config.Architecture
	Files        map[spread.Class][2]int // median, p90
	Selected     []spread.Signal
	Units        []spread.Signal `json:",omitempty"` // all qualifying unit levels
	Deferred     int
	Gap          bool
	Attempt      *ledger.Attempt
	Answers      []roles.SpreadAnswer
	Unfiled      map[string]string
	Coverage     *spread.CohortCost        `json:",omitempty"`
	Measurements []Measurement             `json:",omitempty"`
	Qualifying   map[spread.Measure]int    `json:",omitempty"`
	Findings     map[string]spread.Finding `json:",omitempty"`
	Omissions    Omissions
	Movement     []spread.Movement `json:",omitempty"`
}

// Review is the pending review, which holds the cursor at End until it
// settles.
type Review struct {
	End             string
	Selected        []spread.Signal   // levels only; support is rebuilt from history
	Evidence        []spread.Evidence // admitted citation and match IDs
	Undispatched    int
	UndispatchedErr string
	Interruptions   int             `json:",omitempty"`
	Interrupted     *ledger.Attempt `json:",omitempty"` // last interrupted launch, with accumulated spend
	Attempt         *ledger.Attempt
	Raw             json.RawMessage `json:",omitempty"`
	RepairSession   string          `json:",omitempty"` // Raw is the answer still waiting for its repair turn
	Answers         []roles.SpreadAnswer
	Drafts          []issue.Draft
	Validated       bool
}

func (d *Document) bind(key string, number int) {
	if d.Filed == nil {
		d.Filed = map[string]int{}
	}
	d.Filed[key] = number
}

// ID names a key in the document and to the reviewer.
func ID(key spread.Key) string {
	data, _ := json.Marshal(key)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// Store holds the document. An absent row loads as the zero Document.
type Store interface {
	Load() (Document, error)
	Edit(edit func(*Document)) error
}

// NewDocument is what a stored row decodes over, so that a row written before a
// setting existed can still be measured.
func NewDocument() Document { return Document{Settings: spread.Defaults()} }

// Repository is the document as filing keeps what a repository review filed,
// which has no home issue.
type Repository struct{ Store Store }

// Filed returns the issue standing for each filed draft key.
func (r Repository) Filed() (map[string]int, error) {
	doc, err := r.Store.Load()
	return doc.Filed, err
}

// Bind records the issue standing for each draft key.
func (r Repository) Bind(filed map[string]int) error {
	return r.Store.Edit(func(doc *Document) {
		for key, number := range filed {
			doc.bind(key, number)
		}
	})
}

// Launches keeps the review's launch in the document. The review is no
// issue's, so no spend cap admits or refuses it.
type Launches struct{ Store Store }

// Admit refuses nothing.
func (Launches) Admit(time.Time, config.Limits, bool) error { return nil }

// Grant records the launch of a.
func (w Launches) Grant(a ledger.Attempt, _ config.Limits, _ jobs.GrantFacts) error {
	a.Outcome, a.Detail = "", ""
	return w.Store.Edit(func(d *Document) {
		d.Pending.Attempt, d.Pending.Raw, d.Pending.RepairSession = &a, nil, ""
	})
}

// Holds is false, since there is no cap for a recorded launch to hold.
func (Launches) Holds(time.Time) bool { return false }

// Save commits a completed result together with its usage, so that a restart
// can validate it against the reserved evidence IDs without relaunching.
func (w Launches) Save(a ledger.Attempt, result json.RawMessage) error {
	if result == nil {
		a.Outcome, a.Detail = "", ""
	}
	return w.Store.Edit(func(d *Document) {
		// The runner can withdraw a grant that the drain kept from launching.
		if result == nil && len(a.Turns) == 0 {
			d.Pending.Attempt, d.Pending.Raw = nil, nil
			return
		}
		d.Pending.Attempt = &a
		d.Pending.Raw = result
	})
}

// advance moves the cursor and every stored name together. Dispositions keep
// their level, answer, eligible end, failure and standing issue under the
// translated key. A key with an ended name stays under its last revision,
// outside selection, so a reused path starts fresh. Its successors are
// evidence and inherit nothing.
func (d *Document) advance(end string, steps int, names spread.Translation) {
	carried := make(map[string]Tracked, len(d.Dispositions))
	for _, k := range d.Dispositions {
		key, links := names.TranslateKey(k.Key, d.Cursor)
		var related []spread.Name
		for _, name := range k.Related {
			link := names.Follow(name)
			related = append(append(related, link.Name), link.Successors...)
		}
		for _, link := range links {
			related = append(related, link.Successors...)
		}
		k.Key, k.Related = key, nil
		for _, name := range related {
			if !slices.Contains(k.Related, name) {
				k.Related = append(k.Related, name)
			}
		}
		carried[ID(key)] = k
	}
	d.Dispositions, d.Cursor = carried, end
	d.Sequence += steps
	d.CheckLegacyPaths = false
}

// relatedIssues finds standing issues whose identity ended at a split now
// covering one of the key's files, or was lost with the same path in a
// history gap. They are offered as matches and never count as coverage.
func (d Document) relatedIssues(key spread.Key, end string) []int {
	var numbers []int
	current := key.Names(end)
	for _, k := range d.Dispositions {
		if k.Issue == 0 || k.Key.Active() {
			continue
		}
		matches := func(n spread.Name) bool {
			return slices.ContainsFunc(current, func(c spread.Name) bool { return c.Path == n.Path && c.Unit == n.Unit })
		}
		if slices.ContainsFunc(k.Key.Names(d.Cursor), func(n spread.Name) bool { return n.State == spread.Lost && matches(n) }) ||
			slices.ContainsFunc(k.Related, func(n spread.Name) bool { return n.State != spread.Retired && matches(n) }) {
			numbers = append(numbers, k.Issue)
		}
	}
	slices.Sort(numbers)
	return slices.Compact(numbers)
}

func samePathClasses(a, b config.Architecture) bool {
	return slices.Equal(a.Code, b.Code) && slices.Equal(a.Tests, b.Tests) && slices.Equal(a.Docs, b.Docs)
}

func windowPaths(paths config.Architecture) config.Architecture {
	// Path globs within each class form a union. Reordering them or editing
	// the scout's other settings does not invalidate earlier judgments.
	ordered := func(globs []string) []string {
		globs = slices.Clone(globs)
		slices.Sort(globs)
		return slices.Compact(globs)
	}
	return config.Architecture{Code: ordered(paths.Code), Tests: ordered(paths.Tests), Docs: ordered(paths.Docs)}
}

// Reason bounds and neutralises a stored reason to one line for showing.
func Reason(s string) string {
	// Neutralisation can add runes, so cap the rendered line as well.
	return ledger.OneLine(issue.Neutralise(ledger.OneLine(s, field.LineCap)), field.LineCap)
}

// UnitRows returns the unit rows the window at the cursor recorded and the
// issue recorded for each. There are none without a window measured under the
// path classes of paths.
func (d Document) UnitRows(paths config.Architecture) (units []spread.Signal, issueOf func(spread.Key) int, ok bool) {
	summary, found := d.Summaries[d.Cursor]
	if !found || !samePathClasses(summary.Paths, windowPaths(paths)) {
		return nil, nil, false
	}
	return summary.Units, func(key spread.Key) int { return d.Dispositions[ID(key)].Issue }, true
}
