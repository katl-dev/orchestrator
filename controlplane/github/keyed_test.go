package github

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestClassifyCreate(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want CreateEnding
	}{
		{"success", nil, Created},
		{"dial", fmt.Errorf("wrapped: %w", &net.OpError{Op: "dial", Err: context.DeadlineExceeded}), Refused},
		{"dns", &net.DNSError{}, Refused},
		{"certificate", &tls.CertificateVerificationError{}, Refused},
		{"TLS header", tls.RecordHeaderError{}, Refused},
		{"rate limit", &rateLimitError{}, Refused},
		{"existing pull request", &StatusError{Status: 422, Message: "A pull request already exists for this head"}, Landed},
		{"pending review", &StatusError{Status: 422, Message: "You already have a pending review"}, Landed},
		{"validation", &StatusError{Status: 422, Message: "Title is required"}, Refused},
		{"server error", &StatusError{Status: 500}, Unknown},
		{"timeout", context.DeadlineExceeded, Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyCreate(tc.err); got != tc.want {
				t.Fatalf("ClassifyCreate returned %v, want %v", got, tc.want)
			}
		})
	}
}

type keyedFixture struct {
	now       time.Time
	saved     KeyedCreate
	creates   int
	lookups   int
	createErr error
	lookupErr error
	objects   []Keyed
	deletes   []int64
	retired   []retirement
}

type retirement struct {
	object Keyed
	delay  time.Duration
}

func newKeyedFixture() *keyedFixture {
	return &keyedFixture{now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
}

func (f *keyedFixture) step(t *testing.T, kind string, repeat bool) (Progress, error) {
	t.Helper()
	state := f.saved
	return state.Step(t.Context(), f.now, kind, "key", Scope{
		Repeat: repeat,
		Create: func(context.Context) (int64, error) {
			if f.saved.IntentAt.IsZero() || f.saved.ObjectID != 0 || f.saved.Refused || f.saved.Unknown || f.saved.Landed {
				t.Fatalf("create called without a saved unresolved intent: %+v", f.saved)
			}
			f.creates++
			err := f.createErr
			f.createErr = nil
			return int64(f.creates), err
		},
		Lookup: func(ctx context.Context) ([]Keyed, error) {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 30*time.Second {
				t.Fatal("lookup lacks a 30-second timeout")
			}
			f.lookups++
			return f.objects, f.lookupErr
		},
		Delete: func(_ context.Context, id int64) error {
			f.deletes = append(f.deletes, id)
			return &StatusError{Status: http.StatusNotFound}
		},
		Retired: func(_ context.Context, kind, key string, id int64, delay time.Duration) error {
			f.retired = append(f.retired, retirement{Keyed{ID: id, Kind: kind, Key: key}, delay})
			return nil
		},
		Save: func(context.Context) error {
			f.saved = state
			return nil
		},
	})
}

func (f *keyedFixture) advance(t *testing.T, kind string, repeat bool) Progress {
	t.Helper()
	p, err := f.step(t, kind, repeat)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *keyedFixture) next(t *testing.T, kind string, repeat bool) Progress {
	t.Helper()
	f.now = f.saved.NextAt
	return f.advance(t, kind, repeat)
}

// A timeout or server error cannot prompt a second create before the third
// lookup, when the first comment appears.
func TestKeyedCreateObservesUnknown(t *testing.T) {
	for _, createErr := range []error{context.DeadlineExceeded, &StatusError{Status: 500}} {
		t.Run(createErr.Error(), func(t *testing.T) {
			f := newKeyedFixture()
			f.createErr = createErr
			for range 2 {
				if p := f.advance(t, "comment", true); p.Done || p.After < 8*time.Second || p.After > 10*time.Second {
					t.Fatalf("initial observation progress = %+v", p)
				}
			}
			if f.creates != 1 || f.lookups != 0 {
				t.Fatalf("before the first lookup: %d creates and %d lookups", f.creates, f.lookups)
			}
			for _, backoff := range []time.Duration{20 * time.Second, 40 * time.Second} {
				if p := f.next(t, "comment", true); p.Done || p.After < backoff*4/5 || p.After > backoff {
					t.Fatalf("empty lookup progress = %+v", p)
				}
			}
			f.objects = []Keyed{{ID: 1, Kind: "comment", Key: "key"}}
			if p := f.next(t, "comment", true); !p.Done || f.saved.ObjectID != 1 || f.creates != 1 || f.lookups != 3 {
				t.Fatalf("third lookup: progress %+v, fixture %+v", p, f)
			}
		})
	}
}

// A failed lookup cannot close the window early. A stray seen during the
// watch must leave the replacement checkpoint intact, even on a delete 404.
func TestKeyedCreateRepeatsAndRetiresStray(t *testing.T) {
	f := newKeyedFixture()
	f.createErr = context.DeadlineExceeded
	f.advance(t, "comment", true)
	intentAt := f.saved.IntentAt
	f.next(t, "comment", true)
	before := f.saved
	f.lookupErr = errors.New("lookups unavailable")
	f.now = f.saved.NextAt
	if _, err := f.step(t, "comment", true); !errors.Is(err, f.lookupErr) || f.saved != before {
		t.Fatalf("failed lookup: error %v, state %+v", err, f.saved)
	}
	f.lookupErr = nil
	for range 3 {
		if p := f.next(t, "comment", true); p.Done || f.creates != 1 {
			t.Fatalf("repeat before five empty lookups: progress %+v, fixture %+v", p, f)
		}
	}
	if p := f.next(t, "comment", true); !p.Done || p.After < 4*time.Minute || p.After > 5*time.Minute ||
		f.creates != 2 || f.lookups != 6 || f.saved.ObjectID != 2 || f.saved.IntentAt != intentAt {
		t.Fatalf("fifth empty lookup: progress %+v, fixture %+v", p, f)
	}

	stray := Keyed{ID: 1, Kind: "comment", Key: "key"}
	f.objects = []Keyed{stray, {ID: 2, Kind: "comment", Key: "key"}}
	p := f.next(t, "comment", true)
	want := []retirement{{stray, f.now.Sub(intentAt)}}
	if !p.Done || f.saved.ObjectID != 2 || !reflect.DeepEqual(f.deletes, []int64{1}) || !reflect.DeepEqual(f.retired, want) {
		t.Fatalf("watch: progress %+v, fixture %+v, want retirement %+v", p, f, want)
	}
	f.now = f.saved.RepeatedAt.Add(time.Hour)
	if p := f.advance(t, "comment", true); !p.Done || p.After != 0 || f.lookups != 7 || f.creates != 2 {
		t.Fatalf("watch expiration: progress %+v, fixture %+v", p, f)
	}
}

func TestKeyedCreateRetriesDialRefusalImmediately(t *testing.T) {
	f := newKeyedFixture()
	f.createErr = &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
	if _, err := f.step(t, "comment", true); err == nil || !f.saved.Refused {
		t.Fatalf("refusal: error %v, state %+v", err, f.saved)
	}
	if p := f.advance(t, "comment", true); !p.Done || f.creates != 2 || f.lookups != 0 {
		t.Fatalf("retry after dial refusal: progress %+v, fixture %+v", p, f)
	}
}

func TestKeyedCreateKeepsLookingForExistingPullRequest(t *testing.T) {
	f := newKeyedFixture()
	f.createErr = &StatusError{Status: 422, Message: "A pull request already exists for this head"}
	f.advance(t, "pull-request", true)
	for range 6 {
		if p := f.next(t, "pull-request", true); p.Done || p.After < 4*time.Minute || p.After > 5*time.Minute || f.creates != 1 {
			t.Fatalf("looking for existing pull request: progress %+v, fixture %+v", p, f)
		}
	}
	f.objects = []Keyed{{ID: 8, Kind: "pull-request", Key: "key"}}
	if p := f.next(t, "pull-request", true); !p.Done || f.saved.ObjectID != 8 || f.creates != 1 {
		t.Fatalf("found existing pull request: progress %+v, fixture %+v", p, f)
	}
}

func TestKeyedCreateLeavesIssueUnconfirmed(t *testing.T) {
	f := newKeyedFixture()
	f.createErr = context.DeadlineExceeded
	f.advance(t, "issue", false)
	for range 4 {
		if p := f.next(t, "issue", false); p.Unconfirmed || p.After <= 0 {
			t.Fatalf("issue window closed early: %+v", p)
		}
	}
	f.next(t, "issue", false)
	if p := f.advance(t, "issue", false); !p.Unconfirmed || p.Done || p.After != 0 || f.creates != 1 || f.lookups != 5 {
		t.Fatalf("issue after the observation window: progress %+v, fixture %+v", p, f)
	}
}
