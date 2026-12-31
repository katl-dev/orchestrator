// Package decisions reconciles Decisions and Approvals on behalf of the
// controllers that ask for them.
package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

type GitHub interface {
	// Comments lists the App's own comments on an issue or pull request.
	Comments(ctx context.Context, number int) ([]Comment, error)
	CreateComment(ctx context.Context, number int, body string) (int64, error)
	DeleteComment(ctx context.Context, number int, id int64) error
	Labels(ctx context.Context, number int) ([]string, error)
	IssueTimeline(ctx context.Context, number int) ([]github.IssueEvent, error)
	EnsureLabel(ctx context.Context, number int, label string) error
	// OpenPullRequest returns the number of the WorkItem's open pull request
	// for an issue, or 0 when it has none.
	OpenPullRequest(ctx context.Context, issue int) (int, error)
}

type Comment = github.Comment

type Asker interface {
	// Send is idempotent per batch ID.
	Send(ctx context.Context, b Batch) error
	// Result returns a nil result if the attempt ended without one.
	Result(ctx context.Context, b Batch) (result json.RawMessage, ended bool, err error)
}

const (
	DefaultWindow   = 10 * time.Minute
	DefaultMaxBatch = 8
	// Controller schedules a further pass only for a positive duration.
	nextPass = time.Millisecond
)

type Config struct {
	Prefix   string
	Window   time.Duration
	MaxBatch int
	Now      func() time.Time
}

type Decisions struct {
	store *controlplane.Store
	gh    GitHub
	asker Asker
	cfg   Config

	// Asking controllers share this instance. Serialize batch selection and
	// the intent-to-checkpoint intervals so no two local passes create a
	// comment or claim overlapping members concurrently.
	mu sync.Mutex
}

func New(store *controlplane.Store, gh GitHub, asker Asker, cfg Config) (*Decisions, error) {
	if store == nil || gh == nil || !ruleName.MatchString(cfg.Prefix) || cfg.Window < 0 || cfg.MaxBatch < 0 {
		return nil, errors.New("invalid decisions configuration")
	}
	if cfg.Window == 0 {
		cfg.Window = DefaultWindow
	}
	if cfg.MaxBatch == 0 {
		cfg.MaxBatch = DefaultMaxBatch
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Decisions{store: store, gh: gh, asker: asker, cfg: cfg}, nil
}

// SetAsker wires the attempt dispatcher into this Decisions service.
func (d *Decisions) SetAsker(asker Asker) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asker = asker
}

type Question struct {
	Target     int
	Rule       string
	Cause      string
	Kind       string
	Context    string
	Text       string
	Options    []string
	Default    string
	Deadline   time.Duration
	Escalation Escalation
	Urgent     bool
	Links      []int
}

type Escalation string

const (
	EscalationDirection Escalation = "direction"
	EscalationAccess    Escalation = "access"
)

type (
	State         string
	ApprovalState string
)

const (
	Pending                 = "pending"
	Answered  State         = "answered"
	Defaulted State         = "defaulted"
	Escalated State         = "escalated"
	Granted   ApprovalState = "granted"
)

type Outcome struct {
	State  State
	Choice string
}

type decisionRecord struct {
	Question    Question                      `json:"question"`
	AskedAt     time.Time                     `json:"asked_at"`
	Round       int                           `json:"round"`
	Alone       bool                          `json:"alone"`
	BatchID     string                        `json:"batch_id,omitempty"`
	Answer      string                        `json:"answer,omitempty"`
	AnsweredBy  string                        `json:"answered_by,omitempty"`
	Reason      string                        `json:"reason,omitempty"`
	AnswerCause string                        `json:"answer_cause,omitempty"`
	Choice      string                        `json:"choice,omitempty"`
	Posts       map[string]github.KeyedCreate `json:"posts,omitempty"`
}

const deadlineAnswerCause = "deadline"

var ruleName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

func (r decisionRecord) deadline() time.Time { return r.AskedAt.Add(r.Question.Deadline) }

func awaitingAnswer(phase string) bool { return phase == "waiting" || phase == "sent" }

func (q Question) validate() error {
	if q.Target <= 0 || !ruleName.MatchString(q.Rule) || q.Cause == "" || strings.Contains(q.Cause, "/") ||
		strings.TrimSpace(q.Kind) == "" || strings.TrimSpace(q.Text) == "" || q.Deadline <= 0 ||
		!slices.Contains(q.Options, q.Default) {
		return errors.New("invalid decision question")
	}
	for _, option := range q.Options {
		if strings.TrimSpace(option) == "" || option == "maintainer" {
			return fmt.Errorf("invalid decision option %q", option)
		}
	}
	switch q.Escalation {
	case "", EscalationDirection, EscalationAccess:
	default:
		return fmt.Errorf("invalid decision escalation %q", q.Escalation)
	}
	for _, number := range q.Links {
		if number <= 0 {
			return fmt.Errorf("invalid decision link %d", number)
		}
	}
	return nil
}

func (d *Decisions) Settle(ctx context.Context, q Question) (outcome Outcome, after time.Duration, err error) {
	if err := q.validate(); err != nil {
		return Outcome{}, 0, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.asker == nil {
		return Outcome{}, 0, errors.New("settling a decision requires an asker")
	}
	key := controlplane.Key{Kind: controlplane.Decision, ID: fmt.Sprintf("%d/%s/%s", q.Target, q.Rule, q.Cause)}
	var record decisionRecord
	row, err := d.load(ctx, key, &record)
	if err != nil {
		return Outcome{}, 0, err
	}
	now := d.cfg.Now()
	pending := Outcome{State: Pending}
	if row.Revision == 0 {
		record = decisionRecord{Question: q, AskedAt: now, Round: 1}
		return pending, nextPass, d.write(ctx, key, row, "asked", "asked", "", &record)
	}
	if err := d.watchPosts(ctx, key, &row, &record, &record.Posts, now, record.Question.Target, 0, record.AnsweredBy); err != nil {
		return pending, 0, err
	}
	defer func() {
		if err == nil {
			after = watchRequeue(after, record.Posts, now)
		}
	}()

	deadline := record.deadline()
	if awaitingAnswer(row.Phase) && !now.Before(deadline) {
		return pending, nextPass, d.takeDefault(ctx, key, row, &record, deadlineAnswerCause)
	}

	switch row.Phase {
	case "asked":
		if after, err := d.post(ctx, key, &row, &record, &record.Posts, now, record.Question.Target, "decision", key.ID, renderDecision(record)); after > 0 || err != nil {
			return pending, after, err
		}
		return pending, nextPass, d.write(ctx, key, row, "waiting", "decision comment posted", "", &record)
	case "waiting":
		after, err := d.wait(ctx, key, row, &record, now)
		return pending, min(after, deadline.Sub(now)), err
	case "sent":
		after, err := d.stepBatch(ctx, key, row, &record, deadline.Sub(now))
		return pending, after, err
	case "answering":
		after, err := d.publishAnswer(ctx, key, row, &record, now)
		return pending, after, err
	case "escalating":
		if after, err := d.post(ctx, key, &row, &record, &record.Posts, now, record.Question.Target, "action-needed", key.ID, d.renderEscalation(record)); after > 0 || err != nil {
			return pending, after, err
		}
		if err := d.gh.EnsureLabel(ctx, record.Question.Target, d.label()); err != nil {
			return pending, 0, err
		}
		return pending, nextPass, d.write(ctx, key, row, "escalated", "action-needed label set", "", &record)
	case "answered", "defaulted", "escalated":
		if row.Phase == "escalated" && record.Choice != "" {
			if after, err := d.post(ctx, key, &row, &record, &record.Posts, now, record.Question.Target, "decision-choice", key.ID, renderChoice(record)); after > 0 || err != nil {
				return pending, after, err
			}
		}
		return Outcome{State: State(row.Phase), Choice: record.Answer}, 0, nil
	default:
		return Outcome{}, 0, fmt.Errorf("decision %q has unexpected phase %q", key.ID, row.Phase)
	}
}

func (d *Decisions) takeDefault(ctx context.Context, key controlplane.Key, row controlplane.Resource, record *decisionRecord, cause string) error {
	record.Answer = record.Question.Default
	record.AnsweredBy = "default"
	record.AnswerCause = cause
	return d.write(ctx, key, row, "answering", cause, "", record)
}

func (d *Decisions) publishAnswer(ctx context.Context, key controlplane.Key, row controlplane.Resource, record *decisionRecord, now time.Time) (time.Duration, error) {
	if after, err := d.post(ctx, key, &row, record, &record.Posts, now, record.Question.Target, "decision-answer", answerKey(key.ID, record.AnsweredBy), renderAnswer(*record)); after > 0 || err != nil {
		return after, err
	}
	switch {
	case record.AnsweredBy == "default":
		return nextPass, d.write(ctx, key, row, "defaulted", "answer comment posted", "", record)
	case record.Answer == "maintainer":
		return nextPass, d.write(ctx, key, row, "escalating", "maintainer", "", record)
	default:
		return nextPass, d.write(ctx, key, row, "answered", "answer comment posted", "", record)
	}
}

func (d *Decisions) load(ctx context.Context, key controlplane.Key, data any) (controlplane.Resource, error) {
	return load(ctx, d.store, key, data)
}

func load(ctx context.Context, store *controlplane.Store, key controlplane.Key, data any) (controlplane.Resource, error) {
	row, err := store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		return row, err
	}
	if err := json.Unmarshal(row.Data, data); err != nil {
		return row, fmt.Errorf("decode %v: %w", key, err)
	}
	return row, nil
}

func (d *Decisions) write(ctx context.Context, key controlplane.Key, row controlplane.Resource, phase, cause, step string, data any) error {
	return write(ctx, d.store, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            phase,
		Cause:            cause,
		Step:             step,
	}, data)
}

func write(ctx context.Context, store *controlplane.Store, key controlplane.Key, change controlplane.Change, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	change.Data = payload
	_, err = store.Write(ctx, key, change)
	return err
}
