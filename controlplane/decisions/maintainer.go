package decisions

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
)

var (
	ErrNotFound      = errors.New("no such record")
	ErrNotOpen       = errors.New("not open to this write")
	ErrInvalidChoice = errors.New("choice is not one the statement offers")
)

type DecisionView struct {
	ID, Phase                          string
	Target                             int
	Rule, Kind, Text                   string
	Options                            []string
	Default                            string
	AskedAt, Deadline                  time.Time
	Escalation                         Escalation
	Answer, AnsweredBy, Reason, Choice string
	AnswerCause                        string
}

func (v DecisionView) Answerable(now time.Time) bool {
	return v.Unanswered() && now.Before(v.Deadline)
}

func (v DecisionView) Unanswered() bool { return awaitingAnswer(v.Phase) }

func (v DecisionView) Escalated() bool { return v.Phase == string(Escalated) }

// DefaultedAtDeadline reports whether the Decision settled on its deadline default.
func (v DecisionView) DefaultedAtDeadline() bool {
	return v.Phase == string(Defaulted) && v.AnswerCause == deadlineAnswerCause
}

type ApprovalView struct {
	ID, Phase              string
	Action                 Action
	Number                 int
	Head, Requester, Quote string
	Authorises             string
}

func (v ApprovalView) Open() bool { return v.Phase == "requested" || v.Phase == "open" }

func decisionView(id, phase string, record decisionRecord) DecisionView {
	q := record.Question
	return DecisionView{
		ID:          id,
		Phase:       phase,
		Target:      q.Target,
		Rule:        q.Rule,
		Kind:        q.Kind,
		Text:        q.Text,
		Options:     q.Options,
		Default:     q.Default,
		AskedAt:     record.AskedAt,
		Deadline:    record.deadline(),
		Escalation:  q.Escalation,
		Answer:      record.Answer,
		AnsweredBy:  record.AnsweredBy,
		Reason:      record.Reason,
		Choice:      record.Choice,
		AnswerCause: record.AnswerCause,
	}
}

// Deliberate duplication: ListHolds scans the same keys for holds, which have
// their own loader and ordering needs. Share the scan if a third Decision
// subtype needs a lister or the key prefix scheme changes.
func ListDecisions(ctx context.Context, store *controlplane.Store) ([]DecisionView, error) {
	keys, err := store.List(ctx, controlplane.Decision)
	if err != nil {
		return nil, err
	}
	var views []DecisionView
	for _, key := range keys {
		if internalDecision(key.ID) {
			continue
		}
		view, err := GetDecision(ctx, store, key.ID)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	slices.SortFunc(views, func(a, b DecisionView) int {
		return cmp.Or(a.Deadline.Compare(b.Deadline), cmp.Compare(a.ID, b.ID))
	})
	return views, nil
}

type HoldView struct {
	ID, Phase  string
	Number, PR int
	Category   HoldCategory
	Cause      string
	What       string
	Released   time.Time
}

// Active includes a hold whose statement or label is still being published.
func (v HoldView) Active() bool {
	return v.Phase == "requested" || v.Phase == "open" || v.Phase == string(Held)
}

// ActiveHoldIssues returns the issue numbers with a hold of any category.
func ActiveHoldIssues(holds []HoldView) map[int]bool {
	held := make(map[int]bool)
	for _, hold := range holds {
		if hold.Active() {
			held[hold.Number] = true
		}
	}
	return held
}

// Raised reports whether publication of the hold has finished, even if it was released.
func (v HoldView) Raised() bool {
	return v.Phase == "open" || v.Phase == string(Held) || v.Phase == string(Released)
}

// PreventsCycleHold reports whether a recorded hold already serves the
// representative, or a cycle hold serves another member of its component.
func (v HoldView) PreventsCycleHold(representative int, members []int) bool {
	return v.Active() && (v.Number == representative ||
		v.Category == HoldDependencyCycle && slices.Contains(members, v.Number))
}

// ListHolds reads the current holds without consulting GitHub.
//
// Deliberate duplication: ListDecisions scans the same keys for public
// Decisions and sorts them by deadline. Share the scan if a third Decision
// subtype needs a lister or the key prefix scheme changes.
func ListHolds(ctx context.Context, store *controlplane.Store) ([]HoldView, error) {
	keys, err := store.List(ctx, controlplane.Decision)
	if err != nil {
		return nil, err
	}
	var views []HoldView
	for _, key := range keys {
		if !strings.HasPrefix(key.ID, holdPrefix) {
			continue
		}
		var hold holdRecord
		row, err := load(ctx, store, key, &hold)
		if err != nil {
			return nil, err
		}
		views = append(views, HoldView{
			ID:       key.ID,
			Phase:    row.Phase,
			Number:   hold.Request.Number,
			PR:       hold.PR,
			Category: hold.Request.Category,
			Cause:    hold.Request.Cause,
			What:     hold.Request.What,
			Released: hold.Released,
		})
	}
	return views, nil
}

func loadDecision(ctx context.Context, store *controlplane.Store, key controlplane.Key) (decisionRecord, controlplane.Resource, error) {
	var record decisionRecord
	row, err := loadPublicRecord(ctx, store, key, &record)
	return record, row, err
}

func internalDecision(id string) bool {
	return strings.HasPrefix(id, batchPrefix) || strings.HasPrefix(id, holdPrefix)
}

func loadPublicRecord(ctx context.Context, store *controlplane.Store, key controlplane.Key, data any) (controlplane.Resource, error) {
	if key.Kind == controlplane.Decision && internalDecision(key.ID) {
		return controlplane.Resource{}, ErrNotFound
	}
	row, err := load(ctx, store, key, data)
	if err == nil && row.Revision == 0 {
		err = ErrNotFound
	}
	return row, err
}

func GetDecision(ctx context.Context, store *controlplane.Store, id string) (DecisionView, error) {
	record, row, err := loadDecision(ctx, store, controlplane.Key{Kind: controlplane.Decision, ID: id})
	if err != nil {
		return DecisionView{}, err
	}
	return decisionView(id, row.Phase, record), nil
}

// AnswerDecision records the answer for Settle to publish. A replay of the
// same maintainer answer is a no-op, even after it has been posted.
func AnswerDecision(ctx context.Context, store *controlplane.Store, id, choice string) (DecisionView, error) {
	key := controlplane.Key{Kind: controlplane.Decision, ID: id}
	record, row, err := loadDecision(ctx, store, key)
	if err != nil {
		return DecisionView{}, err
	}
	view := decisionView(id, row.Phase, record)
	if record.AnsweredBy == "maintainer" && record.Answer == choice {
		return view, nil
	}
	if !view.Answerable(time.Now()) {
		return DecisionView{}, ErrNotOpen
	}
	if !slices.Contains(record.Question.Options, choice) {
		return DecisionView{}, ErrInvalidChoice
	}

	record.Answer = choice
	record.AnsweredBy = "maintainer"
	record.AnswerCause = "maintainer"
	record.Reason = ""
	const phase = "answering"
	if err := write(ctx, store, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            phase,
		Cause:            "maintainer answer",
	}, &record); err != nil {
		return DecisionView{}, err
	}
	return decisionView(id, phase, record), nil
}

// MaintainerChoiceCause identifies the event that ends an escalation's wait.
const MaintainerChoiceCause = "maintainer choice"

// ChooseDecision records the first maintainer choice for Settle to publish.
// A replay of that choice leaves the escalation unchanged.
func ChooseDecision(ctx context.Context, store *controlplane.Store, id, choice string) (DecisionView, error) {
	key := controlplane.Key{Kind: controlplane.Decision, ID: id}
	record, row, err := loadDecision(ctx, store, key)
	if err != nil {
		return DecisionView{}, err
	}
	view := decisionView(id, row.Phase, record)
	if !view.Escalated() {
		return DecisionView{}, ErrNotOpen
	}
	if record.Choice != "" {
		if record.Choice == choice {
			return view, nil
		}
		return DecisionView{}, ErrNotOpen
	}
	if !slices.Contains(record.Question.Options, choice) {
		return DecisionView{}, ErrInvalidChoice
	}

	record.Choice = choice
	if err := write(ctx, store, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            row.Phase,
		Cause:            MaintainerChoiceCause,
		RecordEvent:      true,
	}, &record); err != nil {
		return DecisionView{}, err
	}
	return decisionView(id, row.Phase, record), nil
}

func ListApprovals(ctx context.Context, store *controlplane.Store) ([]ApprovalView, error) {
	keys, err := store.List(ctx, controlplane.Approval)
	if err != nil {
		return nil, err
	}
	var views []ApprovalView
	for _, key := range keys {
		view, err := GetApproval(ctx, store, key.ID)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	slices.SortFunc(views, func(a, b ApprovalView) int { return cmp.Compare(a.ID, b.ID) })
	return views, nil
}

func GetApproval(ctx context.Context, store *controlplane.Store, id string) (ApprovalView, error) {
	var record approvalRecord
	row, err := loadPublicRecord(ctx, store, controlplane.Key{Kind: controlplane.Approval, ID: id}, &record)
	if err != nil {
		return ApprovalView{}, err
	}
	r := record.Request
	return ApprovalView{
		ID:         id,
		Phase:      row.Phase,
		Action:     r.Action,
		Number:     r.Number,
		Head:       r.Head,
		Requester:  r.Requester,
		Quote:      r.Quote,
		Authorises: authorises(r),
	}, nil
}
