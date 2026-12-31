package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/review"
)

const (
	checkAppID = 42
	checkBotID = 304
	checkHead  = "classified-head"
	reviewURL  = "https://github.example/o/r/pull/7#pullrequestreview-91"
)

// Escaping slashes or hashing the key would prevent recovery from matching
// existing check runs.
func TestNewCheck(t *testing.T) {
	for _, tc := range []struct {
		head, name, key string
		state           CheckState
	}{
		{
			"abc123",
			"build",
			"abc123/build",
			CheckState{Status: "queued", Title: "Build queued", Summary: "Waiting for a runner."},
		},
		{
			"def456",
			"seter/build",
			"def456/seter/build",
			CheckState{
				Status:     "completed",
				Conclusion: "success",
				Title:      "Build passed",
				Summary:    "All checks passed.",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := Check{Head: tc.head, Name: tc.name, Key: tc.key, CheckState: tc.state}
			if got := NewCheck(tc.head, tc.name, tc.state); got != want {
				t.Fatalf("check = %+v, want %+v", got, want)
			}
		})
	}
}

type fakeCheckRun struct {
	Check
	appID  int
	hidden bool
}

type checkFixture struct {
	*fakeAPI
	mu         sync.Mutex
	runs       []fakeCheckRun
	loseCreate bool
	omitRuns   bool
	creates    int
	lists      int
	updates    []int64
}

func newCheckFixture(t *testing.T, loseCreate bool) *checkFixture {
	t.Helper()
	api := fakeGitHub(t, false, nil)
	api.accountID = checkBotID
	f := &checkFixture{fakeAPI: api, loseCreate: loseCreate}
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		const checksPath = "/repos/o/r/check-runs"
		switch {
		case r.Method == http.MethodGet:
			f.list(t, w, r)
		case r.Method == http.MethodPost && r.URL.Path == checksPath:
			check, ok := readCheckPayload(t, r)
			if !ok || check.Head == "" || check.Name == "" || check.Key == "" {
				t.Errorf("invalid create payload: %+v", check)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.creates++
			f.runs = append(f.runs, fakeCheckRun{Check: check, appID: checkAppID})
			if f.loseCreate {
				f.loseCreate = false
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			reply(t, w, map[string]int{"id": len(f.runs)})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, checksPath+"/"):
			id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, checksPath+"/"), 10, 64)
			check, ok := readCheckPayload(t, r)
			if !ok || err != nil || id <= 0 || id > int64(len(f.runs)) {
				t.Errorf("invalid check update to %s", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.updates = append(f.updates, id)
			f.runs[id-1].CheckState = check.CheckState
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}
	return f
}

func readCheckPayload(t *testing.T, r *http.Request) (Check, bool) {
	t.Helper()
	var payload struct {
		Head       string `json:"head_sha"`
		Name       string
		Key        string `json:"external_id"`
		Status     string
		Conclusion json.RawMessage
		Output     struct{ Title, Summary string }
	}
	err := json.NewDecoder(r.Body).Decode(&payload)
	if err != nil || r.Header.Get("Content-Type") != "application/json" ||
		payload.Status == "" || payload.Output.Title == "" || payload.Output.Summary == "" {
		t.Errorf("invalid check payload %+v: %v", payload, err)
		return Check{}, false
	}
	var conclusion string
	if payload.Conclusion != nil {
		if err := json.Unmarshal(payload.Conclusion, &conclusion); err != nil || conclusion == "" {
			t.Errorf("empty conclusion must be omitted, got %s", payload.Conclusion)
			return Check{}, false
		}
	}
	return Check{
		Head: payload.Head,
		Name: payload.Name,
		Key:  payload.Key,
		CheckState: CheckState{
			Status:     payload.Status,
			Conclusion: conclusion,
			Title:      payload.Output.Title,
			Summary:    payload.Output.Summary,
		},
	}, true
}

func (f *checkFixture) list(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	f.lists++
	head, prefix := strings.CutPrefix(r.URL.Path, "/repos/o/r/commits/")
	head, suffix := strings.CutSuffix(head, "/check-runs")
	query := r.URL.Query()
	name := query.Get("check_name")
	page := 1
	var err error
	if query.Has("page") {
		page, err = strconv.Atoi(query.Get("page"))
	}
	const pageSize = 100
	if !prefix || !suffix || head == "" || name == "" || query.Has("app_id") ||
		query.Get("per_page") != "100" || err != nil || page < 1 {
		t.Errorf("invalid check list: %s", r.URL)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if f.omitRuns {
		reply(t, w, map[string]any{})
		return
	}
	runs := make([]map[string]any, 0)
	for i := len(f.runs) - 1; i >= 0; i-- {
		run := f.runs[i]
		if run.hidden || run.Head != head || !strings.EqualFold(run.Name, name) {
			continue
		}
		var app any
		if run.appID != 0 {
			app = map[string]int{"id": run.appID}
		}
		var conclusion any
		if run.Conclusion != "" {
			conclusion = run.Conclusion
		}
		runs = append(runs, map[string]any{
			"id":          i + 1,
			"app":         app,
			"name":        run.Name,
			"external_id": run.Key,
			"status":      run.Status,
			"conclusion":  conclusion,
			"output":      map[string]string{"title": run.Title, "summary": run.Summary},
		})
		if query.Get("filter") != "all" {
			// The default filter hides the older run.
			break
		}
	}
	begin := min((page-1)*pageSize, len(runs))
	end := min(begin+pageSize, len(runs))
	if end < len(runs) {
		query.Set("page", strconv.Itoa(page+1))
		w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, f.baseURL, r.URL.EscapedPath(), query.Encode()))
	}
	reply(t, w, map[string]any{"check_runs": runs[begin:end]})
}

func (f *checkFixture) step(t *testing.T, now time.Time, saved *KeyedCreate, wanted Check) Progress {
	t.Helper()
	intent := *saved
	progress, err := f.KeepCheck(t.Context(), now, &intent, wanted, func(context.Context) error {
		*saved = intent
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return progress
}

func (f *checkFixture) seed(check Check, appID int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, fakeCheckRun{Check: check, appID: appID})
}

func (f *checkFixture) hide(id int64, hidden bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[id-1].hidden = hidden
}

func (f *checkFixture) assertRun(t *testing.T, id int64, wanted Check) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if id <= 0 || id > int64(len(f.runs)) {
		t.Fatalf("check run %d absent", id)
	}
	if got := f.runs[id-1].Check; got != wanted {
		t.Fatalf("check run %d = %+v, want %+v", id, got, wanted)
	}
}

func (f *checkFixture) assertWrites(t *testing.T, creates int, updates ...int64) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != creates || !slices.Equal(f.updates, updates) {
		t.Fatalf("created %d runs and patched %v, want %d creates and patches to %v", f.creates, f.updates, creates, updates)
	}
}

// Every outcome replaces the queued state on the same run. A repeated pass
// sends neither a POST nor a PATCH, even when conclusion is absent in the list.
func TestKeepReviewCheckTransitions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict review.Verdict
	}{
		{"approve", review.Approve},
		{"changes", review.Changes},
		{"design", review.Design},
		{"neutral", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCheckFixture(t, false)
			var saved KeyedCreate
			queued := QueuedReviewCheck("seter & tools", checkHead, true)
			for range 2 {
				if p := f.step(t, f.now, &saved, queued); !p.Done || saved.ObjectID != 1 {
					t.Fatalf("queued: progress %+v, saved intent %+v", p, saved)
				}
				f.assertRun(t, 1, queued)
				f.assertWrites(t, 1)
			}
			wanted := NoReviewNeededCheck("seter & tools", checkHead, true)
			if tc.verdict != "" {
				var err error
				wanted, err = ConcludedReviewCheck("seter & tools", checkHead, true, tc.verdict, reviewURL)
				if err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if p := f.step(t, f.now, &saved, wanted); !p.Done || saved.ObjectID != 1 {
					t.Fatalf("concluded: progress %+v, saved intent %+v", p, saved)
				}
				f.assertRun(t, 1, wanted)
				f.assertWrites(t, 1, 1)
			}
		})
	}
}

// A lost response must be observed on a later page, behind a full page of
// foreign or mismatched runs. Only the App's exact name and key may be adopted.
func TestKeepCheckAdoptsLostCreateAcrossPages(t *testing.T) {
	f := newCheckFixture(t, true)
	var saved KeyedCreate
	queued := QueuedReviewCheck("seter", checkHead, false)
	if p := f.step(t, f.now, &saved, queued); p.Done || p.After == 0 || !saved.Unknown {
		t.Fatalf("lost create: progress %+v, saved intent %+v", p, saved)
	}
	for range 97 {
		f.seed(queued, checkBotID)
	}
	f.seed(queued, 0)
	wrong := queued
	wrong.Name = strings.ToUpper(queued.Name)
	f.seed(wrong, checkAppID)
	wrong = queued
	wrong.Key = "another-key"
	f.seed(wrong, checkAppID)
	wanted := NoReviewNeededCheck("seter", checkHead, false)
	if p := f.step(t, saved.NextAt, &saved, wanted); !p.Done || saved.ObjectID != 1 {
		t.Fatalf("observed create: progress %+v, saved intent %+v", p, saved)
	}
	f.assertRun(t, 1, wanted)
	f.assertWrites(t, 1, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lists != 2 {
		t.Fatalf("got %d list requests, want the two lookup pages reused by the set", f.lists)
	}
}

// A missing listing must not count as an empty lookup and trigger a repeat.
func TestKeepCheckRejectsMissingListing(t *testing.T) {
	f := newCheckFixture(t, true)
	var saved KeyedCreate
	queued := QueuedReviewCheck("seter", checkHead, false)
	if p := f.step(t, f.now, &saved, queued); p.Done || !saved.Unknown {
		t.Fatalf("lost create: progress %+v, saved intent %+v", p, saved)
	}
	f.mu.Lock()
	f.omitRuns = true
	f.mu.Unlock()
	before := saved
	for range emptyLimit {
		intent := saved
		_, err := f.KeepCheck(t.Context(), saved.NextAt, &intent, queued, func(context.Context) error {
			saved = intent
			return nil
		})
		if err == nil || saved != before {
			t.Fatalf("missing listing: error %v, saved intent %+v, want unchanged %+v", err, saved, before)
		}
		f.assertWrites(t, 1)
	}
	f.mu.Lock()
	f.omitRuns = false
	f.mu.Unlock()
	if p := f.step(t, saved.NextAt, &saved, queued); !p.Done || saved.ObjectID != 1 {
		t.Fatalf("observed create: progress %+v, saved intent %+v", p, saved)
	}
	f.assertWrites(t, 1)
}

// Reject validating only the first page or returning partial results on error.
func TestCheckRunsRejectsInvalidLaterPage(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"missing", `{}`},
		{"null", `{"check_runs":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fakeGitHub(t, false, nil)
			api.rest = func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if query.Get("page") == "2" {
					_, _ = w.Write([]byte(tc.body))
					return
				}
				query.Set("page", "2")
				w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, api.baseURL, r.URL.EscapedPath(), query.Encode()))
				_, _ = w.Write([]byte(`{"check_runs":[{"id":1,"name":"review","app":{"id":42}}]}`))
			}
			const wantErr = "GitHub response lacks check runs"
			if runs, err := api.CheckRuns(t.Context(), checkHead, "review"); runs != nil || err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Errorf("CheckRuns = (%+v, %v), want nil runs and %q", runs, err, wantErr)
			}
			if runs, err := api.MergeCheckRuns(t.Context(), checkHead); runs != nil || err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Errorf("MergeCheckRuns = (%+v, %v), want nil runs and %q", runs, err, wantErr)
			}
		})
	}
}

// An inconclusive observation window permits a repeat. The late original and
// its replacement must both reach the same state during the watch.
func TestKeepCheckUpdatesLateStray(t *testing.T) {
	f := newCheckFixture(t, true)
	var saved KeyedCreate
	queued := QueuedReviewCheck("seter", checkHead, true)
	f.step(t, f.now, &saved, queued)
	f.assertWrites(t, 1)
	f.hide(1, true)
	for i := 1; i <= emptyLimit; i++ {
		p := f.step(t, saved.NextAt, &saved, queued)
		if p.Done != (i == emptyLimit) || p.After == 0 {
			t.Fatalf("lookup %d: progress %+v, saved intent %+v", i, p, saved)
		}
	}
	if saved.ObjectID != 2 {
		t.Fatalf("repeat checkpointed %d, want 2", saved.ObjectID)
	}
	f.assertWrites(t, 2)
	f.hide(1, false)
	wanted := NoReviewNeededCheck("seter", checkHead, true)
	if p := f.step(t, saved.NextAt, &saved, wanted); !p.Done || p.After == 0 {
		t.Fatalf("watch: progress %+v, saved intent %+v", p, saved)
	}
	f.assertRun(t, 1, wanted)
	f.assertRun(t, 2, wanted)
	f.assertWrites(t, 2, 2, 1)
}

// A list that lags the checkpoint must still allow the conclusion by ID.
func TestKeepCheckUpdatesUnlistedCheckpoint(t *testing.T) {
	f := newCheckFixture(t, false)
	var saved KeyedCreate
	f.step(t, f.now, &saved, QueuedReviewCheck("seter", checkHead, false))
	f.hide(1, true)
	wanted := NoReviewNeededCheck("seter", checkHead, false)
	if p := f.step(t, f.now, &saved, wanted); !p.Done {
		t.Fatalf("unlisted checkpoint: progress %+v", p)
	}
	f.assertRun(t, 1, wanted)
	f.assertWrites(t, 1, 1)
	f.hide(1, false)
	f.step(t, f.now, &saved, wanted)
	f.assertWrites(t, 1, 1)
}

// A gate shares the keeper without affecting the review. Changes solely to its
// title or summary also count as state changes.
func TestKeepCheckKeepsGateSeparate(t *testing.T) {
	f := newCheckFixture(t, false)
	var reviewIntent, gateIntent KeyedCreate
	queued := QueuedReviewCheck("seter", checkHead, true)
	f.step(t, f.now, &reviewIntent, queued)
	gate := Check{
		Head:       checkHead,
		Name:       "seter/build",
		Key:        checkHead + "/seter/build",
		CheckState: CheckState{Status: "queued", Title: "Build queued", Summary: "The runner will build the head."},
	}
	f.step(t, f.now, &gateIntent, gate)
	f.assertRun(t, 2, gate)
	f.assertWrites(t, 2)
	gate.Title = "Build scheduled"
	f.step(t, f.now, &gateIntent, gate)
	f.assertRun(t, 2, gate)
	f.assertWrites(t, 2, 2)
	gate.Summary = "The build has a runner."
	f.step(t, f.now, &gateIntent, gate)
	f.assertRun(t, 2, gate)
	f.assertWrites(t, 2, 2, 2)
	f.step(t, f.now, &gateIntent, gate)
	f.assertWrites(t, 2, 2, 2)
	f.assertRun(t, 1, queued)
}

// Reject posting a summary over the Checks API limit, cutting a Unicode
// character in half, or repeatedly patching a check with a bounded summary.
func TestKeepCheckBoundsSummary(t *testing.T) {
	f := newCheckFixture(t, false)
	var saved KeyedCreate
	check := Check{
		Head:       checkHead,
		Name:       "build",
		Key:        checkHead + "/build",
		CheckState: CheckState{Status: "completed", Conclusion: "failure", Title: "Build failed"},
	}
	check.Summary = strings.Repeat("界", 65535)
	f.step(t, f.now, &saved, check)
	f.assertRun(t, 1, check)

	check.Summary += "extra"
	f.step(t, f.now, &saved, check)
	f.step(t, f.now, &saved, check)
	want := check
	const omitted = "\n\nAdditional output omitted."
	want.Summary = strings.Repeat("界", 65535-len(omitted)) + omitted
	f.assertRun(t, 1, want)
	f.assertWrites(t, 1, 1)
}
