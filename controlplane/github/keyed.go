package github

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"time"
)

// CreateEnding describes what the response establishes about a keyed create.
type CreateEnding int

const (
	Created CreateEnding = iota
	Refused
	Landed
	Unknown
)

func ClassifyCreate(err error) CreateEnding {
	if err == nil {
		return Created
	}
	var status *StatusError
	if errors.As(err, &status) && status.Status >= 400 && status.Status < 500 {
		if status.Status == http.StatusUnprocessableEntity &&
			(strings.Contains(status.Message, "A pull request already exists") || strings.Contains(status.Message, "pending review")) {
			return Landed
		}
		return Refused
	}
	var limit *rateLimitError
	var dns *net.DNSError
	var op *net.OpError
	var cert *tls.CertificateVerificationError
	var header tls.RecordHeaderError
	if errors.As(err, &limit) || errors.As(err, &dns) ||
		(errors.As(err, &op) && op.Op == "dial") || errors.As(err, &cert) || errors.As(err, &header) {
		return Refused
	}
	return Unknown
}

const (
	firstLookup = 10 * time.Second
	maxLookup   = 5 * time.Minute
	watchWindow = time.Hour
	emptyLimit  = 5
)

// KeyedCreate is the durable intent and checkpoint for one keyed write.
type KeyedCreate struct {
	IntentAt     time.Time     `json:"intent_at"`
	ObjectID     int64         `json:"comment_id,omitempty"` // Keep the checkpoint field used by existing posts.
	Refused      bool          `json:"refused,omitempty"`
	Unknown      bool          `json:"unknown,omitempty"`
	Landed       bool          `json:"landed,omitempty"`
	EmptyLookups int           `json:"empty_lookups,omitempty"`
	NextAt       time.Time     `json:"next_at,omitzero"`
	Backoff      time.Duration `json:"backoff,omitempty"`
	RepeatedAt   time.Time     `json:"repeated_at,omitzero"`
	Unconfirmed  bool          `json:"unconfirmed,omitempty"`
	Permitted    bool          `json:"permitted,omitempty"`
}

// LookupSince allows for clock skew between the intent and GitHub when
// looking for objects after a lost response.
func (k KeyedCreate) LookupSince() time.Time {
	return k.IntentAt.Add(-5 * time.Minute).UTC()
}

// Release permits one final observation and, if empty, one more create.
// The caller persists the release together with clearing the hold.
func (k *KeyedCreate) Release() {
	if k.Unconfirmed {
		k.Unconfirmed, k.Unknown, k.Permitted = false, true, true
	}
}

// DelayRefusal keeps a save that enqueues its controller from immediately
// replaying a refused write.
func (k *KeyedCreate) DelayRefusal(now time.Time, delay time.Duration) {
	if k.Refused {
		k.NextAt = now.Add(delay)
	}
}

type Keyed struct {
	ID        int64
	Kind, Key string
}

// Scope supplies fresh App-authored objects and persists changes to the intent.
type Scope struct {
	Lookup        func(context.Context) ([]Keyed, error)
	Prepare       func(context.Context) error // Before saving the intent for a POST.
	Create        func(context.Context) (int64, error)
	Delete        func(context.Context, int64) error
	Repeat        bool
	KeepObserving bool // Continue at the capped interval when the window ends without a repeat.
	SharedRefusal bool // A duplicate refusal can refer to another key in this scope.
	Checkpointed  func(ctx context.Context, kind, key string) (id int64, intentAt time.Time, ok bool, err error)
	Retired       func(ctx context.Context, kind, key string, id int64, delay time.Duration) error
	Save          func(context.Context) error
}

type Progress struct {
	Done        bool
	Unconfirmed bool
	After       time.Duration
}

// Watching reports whether a checkpoint has outstanding stray observations.
func (k KeyedCreate) Watching(now time.Time) bool {
	return k.ObjectID != 0 && !k.NextAt.IsZero() &&
		(k.RepeatedAt.IsZero() || now.Before(k.RepeatedAt.Add(watchWindow)))
}

func (k *KeyedCreate) Step(ctx context.Context, now time.Time, kind, key string, scope Scope) (Progress, error) {
	if k.Unconfirmed {
		return Progress{Unconfirmed: true}, nil
	}
	if k.ObjectID != 0 && !k.Watching(now) {
		return Progress{Done: true}, nil
	}
	if now.Before(k.NextAt) {
		return Progress{Done: k.ObjectID != 0, After: k.NextAt.Sub(now)}, nil
	}
	if k.IntentAt.IsZero() || k.Refused {
		return k.create(ctx, now, scope, !k.RepeatedAt.IsZero())
	}
	if k.ObjectID == 0 && !k.Unknown && !k.Landed {
		// The intent was saved, but the process stopped before recording the answer.
		k.Unknown = true
		k.schedule(now, firstLookup)
		return k.save(ctx, now, scope)
	}

	lookupCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	objects, err := scope.Lookup(lookupCtx)
	cancel()
	if err != nil {
		return Progress{}, err
	}
	if _, err := retireOtherKeys(ctx, now, kind, key, objects, scope); err != nil {
		return Progress{}, err
	}
	if k.ObjectID != 0 {
		if err := k.retireOwn(ctx, now, kind, key, objects, scope); err != nil {
			return Progress{}, err
		}
		k.scheduleWatch(now)
		return k.save(ctx, now, scope)
	}
	var found int64
	var duplicates bool
	for _, object := range objects {
		if object.Kind != kind || object.Key != key {
			continue
		}
		if found == 0 {
			found = object.ID
		} else if found != object.ID {
			duplicates = true
		}
	}
	if found != 0 {
		k.Checkpoint(now, found)
		if duplicates && scope.Delete != nil {
			// Save the checkpoint before deleting its strays. Leave cleanup
			// due on retry until the deletes have settled.
			k.NextAt = now
			if err := scope.Save(ctx); err != nil {
				return Progress{}, err
			}
			if err := k.retireOwn(ctx, now, kind, key, objects, scope); err != nil {
				return Progress{}, err
			}
			k.scheduleWatch(now)
		}
		return k.save(ctx, now, scope)
	}
	if k.Landed {
		k.schedule(now, maxLookup)
		return k.save(ctx, now, scope)
	}

	if !k.Permitted && k.EmptyLookups+1 < emptyLimit {
		k.EmptyLookups++
		k.schedule(now, min(2*k.Backoff, maxLookup))
		return k.save(ctx, now, scope)
	}
	if scope.Repeat || k.Permitted {
		return k.create(ctx, now, scope, true)
	}
	if scope.KeepObserving {
		k.schedule(now, maxLookup)
		return k.save(ctx, now, scope)
	}
	k.EmptyLookups++
	k.Unknown = false
	k.Unconfirmed = true
	k.NextAt, k.Backoff = time.Time{}, 0
	return k.save(ctx, now, scope)
}

func (k *KeyedCreate) create(ctx context.Context, now time.Time, scope Scope, repeat bool) (Progress, error) {
	if scope.Prepare != nil {
		if err := scope.Prepare(ctx); err != nil {
			return Progress{}, err
		}
	}
	if k.IntentAt.IsZero() {
		k.IntentAt = now
	}
	if repeat {
		k.RepeatedAt = now
	}
	k.Refused, k.Unknown, k.Landed = false, false, false
	k.Permitted = false
	k.EmptyLookups, k.NextAt, k.Backoff = 0, time.Time{}, 0
	// An intent with no recorded ending makes a retry observe the key before creating.
	if err := scope.Save(ctx); err != nil {
		return Progress{}, err
	}
	createCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	id, err := scope.Create(createCtx)
	cancel()
	if err == nil && id <= 0 {
		err = fmt.Errorf("GitHub returned invalid ID %d for keyed create", id)
	}
	ending := ClassifyCreate(err)
	if scope.SharedRefusal && ending == Landed {
		ending = Unknown
	}
	switch ending {
	case Created:
		k.Checkpoint(now, id)
	case Refused:
		k.Refused = true
		if saveErr := scope.Save(ctx); saveErr != nil {
			return Progress{}, saveErr
		}
		return Progress{}, err
	case Landed:
		k.Landed = true
		k.schedule(now, maxLookup)
	case Unknown:
		k.Unknown = true
		k.schedule(now, firstLookup)
	}
	return k.save(ctx, now, scope)
}

// Checkpoint records a positively identified object for this intent. A caller
// observing the object outside Step must persist this with its own checkpoint.
func (k *KeyedCreate) Checkpoint(now time.Time, id int64) {
	k.ObjectID = id
	k.Unknown, k.Landed = false, false
	k.Refused, k.Unconfirmed, k.Permitted = false, false, false
	k.EmptyLookups = 0
	k.scheduleWatch(now)
}

func (k *KeyedCreate) scheduleWatch(now time.Time) {
	k.NextAt, k.Backoff = time.Time{}, 0
	if !k.RepeatedAt.IsZero() && now.Before(k.RepeatedAt.Add(watchWindow)) {
		k.schedule(now, maxLookup)
	}
}

func (k *KeyedCreate) schedule(now time.Time, backoff time.Duration) {
	k.Backoff = backoff
	k.NextAt = now.Add(backoff - time.Duration(rand.Float64()*float64(backoff/5)))
}

func (k *KeyedCreate) save(ctx context.Context, now time.Time, scope Scope) (Progress, error) {
	if err := scope.Save(ctx); err != nil {
		return Progress{}, err
	}
	return Progress{Done: k.ObjectID != 0, Unconfirmed: k.Unconfirmed, After: max(0, k.NextAt.Sub(now))}, nil
}

func (k *KeyedCreate) retireOwn(ctx context.Context, now time.Time, kind, key string, objects []Keyed, scope Scope) error {
	if scope.Delete == nil {
		return nil
	}
	for _, object := range objects {
		if object.Kind == kind && object.Key == key && object.ID != k.ObjectID {
			if err := retire(ctx, now, object, k.IntentAt, scope); err != nil {
				return err
			}
		}
	}
	return nil
}

func retireOtherKeys(ctx context.Context, now time.Time, kind, key string, objects []Keyed, scope Scope) (map[int64]bool, error) {
	if scope.Delete == nil || scope.Checkpointed == nil {
		return nil, nil
	}
	retired := make(map[int64]bool)
	for _, object := range objects {
		if object.Kind == kind && object.Key == key {
			continue
		}
		id, intentAt, ok, err := scope.Checkpointed(ctx, object.Kind, object.Key)
		if err != nil {
			return nil, err
		}
		if ok && object.ID != id {
			if err := retire(ctx, now, object, intentAt, scope); err != nil {
				return nil, err
			}
			retired[object.ID] = true
		}
	}
	return retired, nil
}

func retire(ctx context.Context, now time.Time, object Keyed, intentAt time.Time, scope Scope) error {
	// The checkpoint keeps identifying the stray on retry. A 404 settles a
	// delete whose response was lost, and a fresh lookup skips absent objects.
	deleteCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	err := scope.Delete(deleteCtx, object.ID)
	cancel()
	var status *StatusError
	if err != nil && (!errors.As(err, &status) || status.Status != http.StatusNotFound) {
		return err
	}
	// A crash after the delete and before Retired can lose the event.
	if scope.Retired != nil {
		return scope.Retired(ctx, object.Kind, object.Key, object.ID, now.Sub(intentAt))
	}
	return nil
}
