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

// Reject ignoring the errors array, losing the top-level message if errors
// has an unexpected shape, or treating other validation refusals as landed.
func TestClassifyGitHubResponse(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	for _, refusal := range []string{"A pull request already exists for this head", pendingRefusal} {
		for _, template := range []string{
			`{"message":%q,"errors":{"unexpected":"shape"}}`,
			`{"message":"Validation failed","errors":[42,%q]}`,
			`{"message":"Validation failed","errors":[{"code":"custom","message":%q}]}`,
		} {
			body := fmt.Sprintf(template, refusal)
			t.Run(body, func(t *testing.T) {
				checkCreateResponse(t, api, body, Landed)
			})
		}
	}
	checkCreateResponse(t, api, `{"message":"Validation failed","errors":[{"message":"Title is required"}]}`, Refused)
}

func checkCreateResponse(t *testing.T, api *fakeAPI, body string, want CreateEnding) {
	t.Helper()
	api.rest = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = fmt.Fprint(w, body)
	}
	_, err := api.CreateIssue(t.Context(), "example", "example body", 0, nil, nil)
	if got := ClassifyCreate(err); got != want {
		t.Fatalf("ClassifyCreate(%s) = %v, want %v (error %v)", body, got, want, err)
	}
	var status *StatusError
	if !errors.As(err, &status) || status.Status != http.StatusUnprocessableEntity || status.Error() != "HTTP 422" {
		t.Fatalf("unexpected status error: %v", err)
	}
}

func TestKeyedCreatePreparesBeforeIntent(t *testing.T) {
	f := newKeyedFixture()
	for _, start := range []KeyedCreate{
		{},
		{IntentAt: f.now.Add(-time.Minute), Refused: true},
		{IntentAt: f.now.Add(-time.Minute), Unknown: true, EmptyLookups: emptyLimit - 1, NextAt: f.now},
	} {
		k := start
		blocked := errors.New("preparation failed")
		var prepared bool
		scope := Scope{
			Repeat: true,
			Lookup: func(context.Context) ([]Keyed, error) { return nil, nil },
			Prepare: func(context.Context) error {
				prepared = true
				return blocked
			},
			Save: func(context.Context) error {
				t.Fatal("saved unprepared intent")
				return nil
			},
			Create: func(context.Context) (int64, error) {
				t.Fatal("created without preparation")
				return 0, nil
			},
		}
		if _, err := k.Step(t.Context(), f.now, "review", "key", scope); !errors.Is(err, blocked) || !prepared || k != start {
			t.Fatalf("preparation with state %+v returned %v and left %+v", start, err, k)
		}
	}
}

func TestKeyedCreateObservesSharedRefusal(t *testing.T) {
	f := newKeyedFixture()
	var k KeyedCreate
	creates := 0
	scope := Scope{
		Repeat:        true,
		SharedRefusal: true,
		Lookup:        func(context.Context) ([]Keyed, error) { return nil, nil },
		Save:          func(context.Context) error { return nil },
		Create: func(context.Context) (int64, error) {
			creates++
			if creates == 1 {
				return 0, &StatusError{Status: http.StatusUnprocessableEntity, Message: pendingRefusal}
			}
			return 2, nil
		},
	}
	if p, err := k.Step(t.Context(), f.now, "review", "key", scope); err != nil || p.Done ||
		!k.Unknown || k.Landed || !k.NextAt.After(f.now) {
		t.Fatalf("shared refusal progress = (%+v, %v), state %+v", p, err, k)
	}
	for i := 1; i <= emptyLimit; i++ {
		p, err := k.Step(t.Context(), k.NextAt, "review", "key", scope)
		if err != nil || p.Done != (i == emptyLimit) {
			t.Fatalf("observation %d = (%+v, %v)", i, p, err)
		}
	}
	if creates != 2 || k.ObjectID != 2 {
		t.Fatalf("after observation: %d creates, state %+v", creates, k)
	}
}
