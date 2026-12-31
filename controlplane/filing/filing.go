// Package filing reconciles batches of issue drafts from a control-loop source.
package filing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

type Config struct {
	MaxBatch int
	Now      func() time.Time
}

type admitter interface {
	IssueAdmitted(context.Context, github.Issue, string) (bool, error)
}

type Filer struct {
	store    *controlplane.Store
	gh       *github.Client
	cache    *github.Cache
	comments github.AppCommentSource
	admitter admitter
	gates    *decisions.Decisions
	cfg      Config
	foundMu  sync.Mutex // Serializes release allotments across filing sources.
}

func New(store *controlplane.Store, gh *github.Client, cache *github.Cache, admitter admitter, gates *decisions.Decisions, cfg Config) (*Filer, error) {
	if store == nil || gh == nil || cache == nil || admitter == nil || gates == nil || cfg.MaxBatch < 0 {
		return nil, errors.New("invalid filing configuration")
	}
	if cfg.MaxBatch == 0 {
		cfg.MaxBatch = 20
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Filer{store: store, gh: gh, cache: cache, comments: gh, admitter: admitter, gates: gates, cfg: cfg}, nil
}

type Batch struct {
	Source int
	Home   int  // The issue whose parent the drafts inherit and where holds go. Zero for a window.
	Found  bool // Apply the release's limits for work no open issue waits on.
	// AuthorFollowUps gives the merged batch a separate key space from other
	// filings sourced from the PR, including journeys and queue removals.
	AuthorFollowUps bool
	// Investigation scopes a spike's batch to the attempt that delivered its report.
	Investigation string
	Drafts        []Draft

	// These inputs come from the controller's recorded decision. All new
	// issues in the batch inherit the same origin.
	Action            issues.FilingAction
	SourceOrigin      issues.FilingOrigin
	DivisionAllowance issues.DivisionAllowance

	spreadReview   string // Separate checkpoint and report refusals without a hold.
	releaseBlocker string // Each blocker has its own intake and hold.
}

func (b Batch) id() string {
	source := strconv.Itoa(b.Source)
	if b.spreadReview != "" {
		return source + "-" + b.spreadReview
	}
	if b.AuthorFollowUps {
		return source + "-followups"
	}
	if b.Investigation != "" {
		return source + "-" + b.Investigation
	}
	if b.releaseBlocker != "" {
		return source + releaseBlockerScope + b.releaseBlocker
	}
	return source
}

func batchSource(id string) (int, error) {
	source, scope, scoped := strings.Cut(id, "-")
	number, err := strconv.Atoi(source)
	if err != nil || number <= 0 || strconv.Itoa(number) != source ||
		scoped && (scope == "" || strings.ContainsAny(scope, "/ \t\r\n")) {
		return 0, fmt.Errorf("invalid filing batch ID %q", id)
	}
	return number, nil
}

type Draft struct {
	Key         string
	Title       field.Line
	Body        field.Prose
	Kind        string
	Defect      bool
	Areas       []string
	Priority    string
	Decisions   []issues.Decision
	Workflow    *roles.OperatorWorkflow
	Parent      int
	ParentDraft string   // Key of an earlier epic draft.
	After       []string // Keys of earlier drafts this draft waits on.
	BlockedBy   []int
	Blocks      []int
	// NoPlan is set for direct tasks, including tasks drafted by the Designer.
	NoPlan bool
}

type State string

const (
	Filing  State = "filing"
	Held    State = "held"
	Filed   State = "filed"
	Refused State = "refused"
)

type Result struct {
	State     State
	Issues    []int  // The standing issue for each draft in order, or zero if pending or over limit.
	OverLimit []bool // Whether each draft was left unfiled by the release limit.
	Pending   *PendingPlacement
}

// PendingPlacement identifies the next child that needs room in an epic.
type PendingPlacement struct {
	DraftKey string `json:"draft_key"`
	Parent   int    `json:"parent"`
	Child    int    `json:"child"`
}

// The store indexes standing, match and create.intent_at, and reads found and
// write.title to report the release's found work.
type draftRecord struct {
	Match         int                     `json:"match,omitempty"`
	Resembles     int                     `json:"resembles,omitempty"`
	Reasons       []issues.Decision       `json:"reasons,omitempty"`
	Labels        []string                `json:"labels,omitempty"`
	Create        github.KeyedCreate      `json:"create"`
	Standing      int                     `json:"standing,omitempty"`
	ParentSettled bool                    `json:"parent_settled,omitempty"`
	Relations     *draftRelations         `json:"relations,omitempty"`
	Epic          bool                    `json:"epic,omitempty"`
	TypeSettled   bool                    `json:"type_settled,omitempty"`
	Workflow      *roles.OperatorWorkflow `json:"workflow,omitempty"`
	Write         *draftWrite             `json:"write,omitempty"`
	Origin        *issues.FilingOrigin    `json:"origin,omitempty"`
	Found         *foundDraft             `json:"found,omitempty"`
	Refusal       string                  `json:"refusal,omitempty"` // A definitive refusal of a spread draft's write.
	// Every create and repair carries this same option. Once settled, it
	// remains the record of what the App wrote, even if the issue changes.
	Priority        string `json:"priority,omitempty"`
	PriorityField   string `json:"priority_field,omitempty"`
	PriorityFieldID int64  `json:"priority_field_id,omitempty"`
	PrioritySettled bool   `json:"priority_settled,omitempty"`
}

// draftWrite is the validated display text planned before filing. Labels and
// priority are saved alongside it in the draft record.
type draftWrite struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type hold struct {
	What     string `json:"what"`
	DraftKey string `json:"draft_key,omitempty"` // Set only for an unconfirmed create.
}

type holdBatch struct {
	Home      int      `json:"home"`
	DraftKeys []string `json:"draft_keys"`
}

func (b Batch) holdOwner() holdBatch {
	keys := make([]string, len(b.Drafts))
	for i, draft := range b.Drafts {
		keys[i] = draft.Key
	}
	return holdBatch{Home: b.Home, DraftKeys: keys}
}

type record struct {
	Drafts          map[string]*draftRecord `json:"drafts,omitempty"`
	Parent          github.IssueRef         `json:"parent"` // Saved default for older drafts without a placement plan.
	Pending         *PendingPlacement       `json:"pending,omitempty"`
	Links           []filingLink            `json:"links,omitempty"`
	Hold            *hold                   `json:"hold,omitempty"`
	HoldSequence    int                     `json:"hold_sequence,omitempty"`
	RefusalReleased bool                    `json:"refusal_released,omitempty"`
	HoldBatch       *holdBatch              `json:"hold_batch,omitempty"` // Owns the hold through the released recheck.
}

type pass struct {
	filer *Filer
	batch Batch
	now   time.Time
	key   controlplane.Key
	row   controlplane.Resource
	record
}

// File advances a batch. Call it again with the same batch after a positive
// delay, including after Filed while a repeated comment is watched for strays.
// Use the calling controller's backoff after an error.
func (f *Filer) File(ctx context.Context, batch Batch) (Result, time.Duration, error) {
	p, err := f.loadPass(ctx, batch)
	if err != nil {
		return Result{}, 0, err
	}
	return p.step(ctx)
}

func (f *Filer) loadPass(ctx context.Context, batch Batch) (*pass, error) {
	if batch.Source <= 0 || batch.Home < 0 || batch.Home == 0 && batch.spreadReview == "" {
		return nil, errors.New("filing requires positive source and home numbers")
	}
	id := batch.id()
	if _, err := batchSource(id); err != nil {
		return nil, err
	}
	key := controlplane.Key{Kind: controlplane.Filing, ID: id}
	row, err := f.store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	p := pass{filer: f, batch: batch, now: f.cfg.Now(), key: key, row: row}
	if row.Revision != 0 {
		if err := json.Unmarshal(row.Data, &p.record); err != nil {
			return nil, err
		}
	}
	return &p, nil
}

func (p *pass) step(ctx context.Context) (Result, time.Duration, error) {
	if p.row.Phase == string(Refused) {
		return p.result(Refused), 0, nil
	}
	// Callers share a row for the source. Let the batch that owns the child
	// resume its placement before another batch advances that row.
	if p.Pending != nil && p.pendingForBatch() == nil {
		return p.result(Filing), placementRecheck, nil
	}
	// Only the held batch can spend its release on a recheck or clear it on success.
	if p.HoldBatch != nil {
		owner := p.batch.holdOwner()
		if owner.Home != p.HoldBatch.Home || !slices.Equal(owner.DraftKeys, p.HoldBatch.DraftKeys) {
			return p.result(Filing), placementRecheck, nil
		}
	}
	if p.Hold != nil {
		released, after, err := p.stepHold(ctx)
		if err != nil || !released {
			return p.result(Held), after, err
		}
	}

	refusal := p.validate()
	if refusal == "" {
		var err error
		refusal, err = p.decide(ctx)
		if err != nil {
			return p.result(p.activeState()), 0, err
		}
	}
	if refusal != "" {
		return p.refuse(ctx, hold{What: refusal})
	}

	var after time.Duration
	for _, draft := range p.batch.Drafts {
		rec := p.Drafts[draft.Key]
		progress, err := p.writeDraft(ctx, draft, rec)
		if err != nil && (rec.Refusal == "" || !github.WriteRefused(err)) {
			return p.result(p.activeState()), 0, err
		}
		after = controlplane.Sooner(after, progress.After)
		if progress.Unconfirmed || rec.Refusal != "" {
			title := draft.Title.Markdown()
			if rec.Write != nil {
				title = rec.Write.Title
			}
			what := fmt.Sprintf("Draft %s (%s) has an unconfirmed create. Lookups read the App's open and closed issues updated since %s.",
				field.CodeSpan(p.markerKey(draft.Key)), field.CodeSpan(title), rec.Create.LookupSince().Format(time.RFC3339))
			if rec.Refusal != "" {
				what = fmt.Sprintf("GitHub refused draft %s (%s): %s.",
					field.CodeSpan(p.markerKey(draft.Key)), field.CodeSpan(title), rec.Refusal)
			}
			if p.batch.spreadReview != "" {
				// Finish placement and field read-back for earlier drafts.
				pending, why, err := p.settle(ctx)
				if err != nil {
					return p.result(Filing), 0, err
				}
				if pending {
					return p.result(Filing), placementRecheck, nil
				}
				if why != "" {
					return p.refuse(ctx, hold{What: why})
				}
			}
			return p.refuse(ctx, hold{What: what, DraftKey: draft.Key})
		}
		if !progress.Done {
			return p.result(Filing), after, nil
		}
	}
	pending, why, err := p.settle(ctx)
	if err != nil {
		return p.result(Filing), 0, err
	}
	if why != "" {
		return p.refuse(ctx, hold{What: why})
	}
	if pending {
		return p.result(Filing), controlplane.Sooner(after, placementRecheck), nil
	}
	if len(p.batch.Drafts) != 0 && (p.row.Phase != string(Filed) || p.RefusalReleased) {
		p.RefusalReleased = false
		p.HoldBatch = nil
		if err := p.save(ctx, Filed, "batch filed"); err != nil {
			return p.result(Filing), 0, err
		}
	}
	return p.result(Filed), after, nil
}

const placementRecheck = 30 * time.Second

func (p *pass) settle(ctx context.Context) (pending bool, refusal string, err error) {
	if err := p.resolveStanding(ctx); err != nil {
		return false, "", err
	}
	if why, err := p.settleTypes(ctx); why != "" || err != nil {
		return false, why, err
	}
	if pending, why, err := p.settleParents(ctx); pending || why != "" || err != nil {
		return pending, why, err
	}
	if why, err := p.settleLinks(ctx); why != "" || err != nil {
		return false, why, err
	}
	return false, "", p.settlePriorities(ctx)
}

func (p *pass) markerKey(key string) string {
	if source, scope, ok := strings.Cut(p.key.ID, releaseBlockerScope); ok && scope == key {
		return originMarkerKey(source, key)
	}
	return originMarkerKey(p.key.ID, key)
}

// originMarkerKey joins the batch ID and the draft key for parseOriginMarkerKey.
func originMarkerKey(batchID, key string) string {
	return batchID + "/" + key
}

// parseOriginMarkerKey checks the full identity before intake uses its source.
func parseOriginMarkerKey(marker string) (batchID, key string, source int, ok bool) {
	batchID, key, ok = strings.Cut(marker, "/")
	if !ok || !issues.ValidDraftKey(key) {
		return "", "", 0, false
	}
	source, err := batchSource(batchID)
	if err != nil {
		return "", "", 0, false
	}
	return batchID, key, source, true
}

func (p *pass) activeState() State {
	if p.row.Phase == string(Filed) {
		return Filed
	}
	return Filing
}

func (p *pass) pendingForBatch() *PendingPlacement {
	if p.Pending != nil && slices.ContainsFunc(p.batch.Drafts, func(d Draft) bool { return d.Key == p.Pending.DraftKey }) {
		return p.Pending
	}
	return nil
}

func (p *pass) result(state State) Result {
	result := Result{
		State:     state,
		Issues:    make([]int, len(p.batch.Drafts)),
		OverLimit: make([]bool, len(p.batch.Drafts)),
	}
	if state == Filing {
		result.Pending = p.pendingForBatch()
	}
	for i, draft := range p.batch.Drafts {
		if rec := p.Drafts[draft.Key]; rec != nil {
			result.Issues[i] = rec.Standing
			result.OverLimit[i] = rec.overLimit()
		}
	}
	return result
}

func (p *pass) save(ctx context.Context, state State, cause string) error {
	data, err := json.Marshal(p.record)
	if err != nil {
		return err
	}
	changed, err := p.filer.store.Write(ctx, p.key, controlplane.Change{
		ExpectedRevision: p.row.Revision,
		Phase:            string(state),
		Data:             data,
		Cause:            cause,
		RecordEvent:      cause != "",
	})
	if changed {
		p.row.Revision++
		p.row.Phase = string(state)
	}
	return err
}

func (p *pass) raise(ctx context.Context, gate hold) (Result, time.Duration, error) {
	p.Hold = &gate
	owner := p.batch.holdOwner()
	p.HoldBatch = &owner
	p.HoldSequence++
	// Persist the cause before asking Decisions to post the statement or set
	// the label. A restart resumes the same hold rather than raising another.
	if err := p.save(ctx, Held, gate.What); err != nil {
		return p.result(Held), 0, err
	}
	_, after, err := p.stepHold(ctx)
	return p.result(Held), after, err
}

func (p *pass) refuse(ctx context.Context, gate hold) (Result, time.Duration, error) {
	if p.batch.spreadReview == "" && (gate.DraftKey != "" || !p.RefusalReleased) {
		return p.raise(ctx, gate)
	}
	p.HoldBatch = nil
	if err := p.save(ctx, Refused, gate.What); err != nil {
		return p.result(p.activeState()), 0, err
	}
	return p.result(Refused), 0, nil
}

func (p *pass) stepHold(ctx context.Context) (bool, time.Duration, error) {
	gate := p.Hold
	state, after, err := p.filer.gates.Hold(ctx, decisions.HoldRequest{
		Number:      p.batch.Home,
		Category:    decisions.HoldFiling,
		Cause:       fmt.Sprintf("%s-%d", p.key.ID, p.HoldSequence),
		What:        gate.What,
		Unconfirmed: gate.DraftKey != "",
	})
	if err != nil || state != decisions.Released {
		return false, after, err
	}
	if gate.DraftKey == "" {
		p.RefusalReleased = true
		for _, draft := range p.batch.Drafts {
			if rec := p.Drafts[draft.Key]; rec != nil && rec.Relations != nil &&
				rec.Relations.ParentRejection != nil && !rec.Relations.ParentRejection.Full {
				rec.Relations.ParentRejection = nil
			}
		}
		for i := range p.Links {
			p.Links[i].Rejection = nil
		}
	} else {
		p.Drafts[gate.DraftKey].Create.Release()
	}
	p.Hold = nil
	if err := p.save(ctx, Filing, "filing hold released"); err != nil {
		return false, 0, err
	}
	return true, 0, nil
}
