// Package spreadread defines a mechanical read of pinned repository history.
package spreadread

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/target"
)

const (
	Head       = "head"
	Window     = "window"
	History    = "history"
	Movement   = "movement"
	Comparison = "comparison"

	// Leave room for the result envelope and the runner's other sync reports.
	PageBytes       = apitransport.MaxMessageSize / 4
	MaxRequestBytes = apitransport.MaxMessageSize / 4
	MaxProblemBytes = 4096
)

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Request fixes all inputs to a read. Base is the PR's own base for Head, the
// earlier end for Comparison, or the cursor for Movement. Limit bounds history
// or movement steps and the comparison's first-parent scan. Window uses the
// configured size. Keys request observations at the pinned end, and Evidence
// adds bounded excerpts and complete finding identities for selected signals.
// Decisions supplies evidence only, keyed by the full first-parent commit ID
// where the sites were checked. A commit outside the window is an error. The
// caller need only include commits supporting the selected keys to stay within
// the request budget.
type Request struct {
	Mode, End, Base string
	ConfigCommit    string
	Limit           int
	Settings        spread.Settings
	Paths           target.SpreadPaths
	Account         *spread.DecisionAccount             `json:",omitempty"`
	Finding         *spread.Finding                     `json:",omitempty"`
	Keys            []spread.Key                        `json:",omitempty"`
	Evidence        bool                                `json:",omitempty"`
	Decisions       map[string][]spread.CheckedDecision `json:",omitempty"`
	Page            int                                 `json:",omitempty"`
}

func (r Request) Validate() error {
	if !gitdiff.IsObjectID(r.End) || !gitdiff.IsObjectID(r.ConfigCommit) ||
		(r.Base != "" && !gitdiff.IsObjectID(r.Base)) {
		return errors.New("spread read requires full pinned commit IDs")
	}
	if err := r.Settings.Validate(); err != nil {
		return err
	}
	if err := r.Paths.Validate(); err != nil {
		return err
	}
	if !r.Paths.Enabled() {
		return errors.New("spread read requires configured path groups")
	}
	if r.Page < 0 || r.Page > (math.MaxInt-PageBytes)/PageBytes {
		return errors.New("invalid spread page")
	}
	if r.Account != nil && (r.Mode != Head || !gitdiff.IsObjectID(r.Account.Revision)) {
		return errors.New("spread decision account requires a pinned head read")
	}
	if r.Finding != nil && (r.Mode != Comparison || !gitdiff.IsObjectID(r.Finding.Revision) ||
		(r.Finding.Head != "" && r.Finding.Head != spread.RepeatedEdit && r.Finding.Head != spread.AuthorDecision)) {
		return errors.New("invalid pinned spread finding")
	}
	if (len(r.Keys) != 0 && r.Mode != Window) || (r.Evidence && len(r.Keys) == 0) {
		return errors.New("spread evidence keys require a window read")
	}
	if len(r.Decisions) != 0 && !r.Evidence {
		return errors.New("spread checked decisions require window evidence")
	}
	for commit := range r.Decisions {
		if !gitdiff.IsObjectID(commit) {
			return errors.New("spread checked decisions require full commit IDs")
		}
	}
	switch r.Mode {
	case Head:
		if r.Base != "" && r.Limit == 0 {
			return nil
		}
	case Window:
		if r.Base == "" && r.Limit == 0 {
			return nil
		}
	case History:
		if r.Base == "" && r.Limit > 0 {
			return nil
		}
	case Movement:
		if r.Base != "" && r.Base != r.End && r.Limit > 0 {
			return nil
		}
	case Comparison:
		if r.Base != "" && r.Base != r.End && r.Finding != nil && r.Limit > r.Settings.Window {
			return nil
		}
	}
	return fmt.Errorf("invalid pins or history bounds for spread read %q", r.Mode)
}

func (r Request) Encode() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(r)
	if len(data) > MaxRequestBytes {
		return nil, errors.New("spread request exceeds the transport budget")
	}
	return data, err
}

func Decode(data []byte) (Request, error) {
	var r Request
	if len(data) == 0 || len(data) > MaxRequestBytes {
		return r, errors.New("invalid spread request size")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return r, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return r, errors.New("trailing data in spread request")
	}
	return r, r.Validate()
}

// ID is the lease key. Pages of the same snapshot have distinct keys.
func (r Request) ID() string {
	page := r.Page
	r.Page = 0
	data, _ := json.Marshal(r)
	return fmt.Sprintf("spread-%x-%d", sha256.Sum256(data), page)
}

// Report contains one bounded page of the deterministic numerical result, or
// an explicit incomplete read. A page is usable only with the full result.
type Report struct {
	ID, Digest string
	Size       int
	Data       []byte
	Incomplete string
}

func (p Report) Valid() bool {
	if p.ID == "" {
		return false
	}
	if p.Incomplete != "" {
		return len(p.Incomplete) <= MaxProblemBytes && p.Digest == "" && p.Size == 0 && len(p.Data) == 0
	}
	return digestPattern.MatchString(p.Digest) && p.Size > 0 && len(p.Data) > 0 && len(p.Data) <= min(PageBytes, p.Size)
}

func (p Report) Matches(r Request) bool {
	if !p.Valid() || p.ID != r.ID() {
		return false
	}
	if p.Incomplete != "" {
		return true
	}
	if len(p.Data) != min(PageBytes, p.Size-r.Page*PageBytes) {
		return false
	}
	return p.Size > PageBytes || (json.Valid(p.Data) && fmt.Sprintf("%x", sha256.Sum256(p.Data)) == p.Digest)
}

func (r Request) Result(data []byte) Report {
	start := r.Page * PageBytes
	if start >= len(data) {
		return Report{ID: r.ID(), Incomplete: "spread page is past the end of the result"}
	}
	return Report{
		ID:     r.ID(),
		Digest: fmt.Sprintf("%x", sha256.Sum256(data)),
		Size:   len(data),
		Data:   slices.Clone(data[start:min(start+PageBytes, len(data))]),
	}
}

// Assemble rejects missing, mixed, or incomplete pages before decoding the
// result. The caller supplies pages in order, starting at page zero.
func Assemble(r Request, pages []Report, result any) error {
	var all []byte
	for i, p := range pages {
		r.Page = i
		if !p.Matches(r) {
			return fmt.Errorf("invalid spread result page %d", i)
		}
		if p.Incomplete != "" {
			return fmt.Errorf("spread result page %d is incomplete: %s", i, p.Incomplete)
		}
		if p.Digest != pages[0].Digest || p.Size != pages[0].Size {
			return fmt.Errorf("invalid or incomplete spread result page %d", i)
		}
		all = append(all, p.Data...)
	}
	if len(pages) == 0 || len(all) != pages[0].Size || fmt.Sprintf("%x", sha256.Sum256(all)) != pages[0].Digest {
		return errors.New("spread result pages do not cover the pinned read")
	}
	return json.Unmarshal(all, result)
}

type HeadResult struct {
	MergeBase string
	Head      spread.Head
}

// HistoryResult lists the first-parent chain newest first. Next is the first
// unread commit when the bound was reached. An empty Next proves the root was read.
type HistoryResult struct {
	Steps []gitdiff.FirstParentStep
	Next  string
}

// WindowResult aligns each distribution and every support index with Steps.
// Findings and evidence are returned only for the keys requested by the caller.
type WindowResult struct {
	Steps               []gitdiff.FirstParentStep
	Files               map[spread.Class]spread.Distribution
	Signals, Historical []spread.Signal
	Findings            []spread.Finding
	Evidence            []spread.WindowEvidence
}

type ComparisonResult struct {
	Comparison                  spread.Comparison
	Before, After               []gitdiff.FirstParentStep
	BeforeSupport, AfterSupport ComparisonSupport
}

// ComparisonSupport aligns support with the contributing steps and the rows
// of a comparison side. Whole-window support is all the steps on that side.
type ComparisonSupport struct {
	Measure, Affected []int
	Names             []NameSupport
}

type NameSupport struct {
	Support []int
	Parts   [][]int
}

func SupportFor(side spread.ComparisonSide) ComparisonSupport {
	support := ComparisonSupport{Measure: side.MeasureSupport, Affected: side.Affected.Support}
	for _, name := range side.Names {
		row := NameSupport{Support: name.Support.Support}
		for _, part := range name.Parts {
			row.Parts = append(row.Parts, part.Support)
		}
		support.Names = append(support.Names, row)
	}
	return support
}
