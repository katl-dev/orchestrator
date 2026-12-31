package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review"
)

const (
	testReviewPR     = 7
	testReviewHead   = "judged-head"
	testReviewPrefix = "seter"
	testReviewPath   = "/repos/o/r/pulls/7"
	testReviewsPath  = testReviewPath + "/reviews"
	testReviewBot    = 304
	pendingRefusal   = "You already have a pending review on this pull request"
)

type fakeReview struct {
	ID       int64           `json:"id"`
	State    string          `json:"state"`
	Head     string          `json:"commit_id"`
	Body     string          `json:"body"`
	Comments []reviewComment `json:"comments"`
	User     struct{ ID int }
}

type reviewFixture struct {
	*fakeAPI
	mu         sync.Mutex
	reviews    []fakeReview
	late       *fakeReview
	loseCreate bool
	loseSubmit bool
	failRead   string
	creates    int
	submits    []int64
	deletes    []int64
	stateReads []int64
	progress   map[string]ReviewRecord
	retired    []int64
}

func newReviewFixture(t *testing.T) *reviewFixture {
	t.Helper()
	api := fakeGitHub(t, false, nil)
	api.accountID = testReviewBot
	f := &reviewFixture{fakeAPI: api, progress: make(map[string]ReviewRecord)}
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == f.failRead {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testReviewPath:
			reply(t, w, map[string]any{
				"base": map[string]string{"ref": "release/main", "sha": "old-base"},
				"head": map[string]string{"sha": "current-head"},
			})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/repos/o/r/compare/release%2Fmain..."+testReviewHead:
			reply(t, w, map[string]any{"files": []map[string]string{
				{"filename": "src/live.go", "patch": "@@ -10,2 +10,3 @@\n context\n-old\n+new\n+last\n@@ -50,2 +51,0 @@\n-old\n-old too\n@@ -60 +59 @@\n-old\n+new"},
				{"filename": "src/no-patch"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == testReviewsPath:
			f.list(t, w, r)
		case r.Method == http.MethodPost && r.URL.Path == testReviewsPath:
			f.create(t, w, r)
		case strings.HasPrefix(r.URL.Path, testReviewsPath+"/"):
			f.byID(t, w, r)
		default:
			t.Errorf("unexpected review request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}
	return f
}

func (f *reviewFixture) list(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	if r.URL.Query().Get("per_page") != "100" {
		t.Errorf("review list page size = %s", r.URL)
	}
	page := f.reviews
	if r.URL.Query().Get("page") == "2" {
		page = page[1:]
	} else if len(page) > 1 {
		w.Header().Set("Link", fmt.Sprintf("<%s%s?per_page=100&page=2>; rel=\"next\"", f.baseURL, testReviewsPath))
		page = page[:1]
	}
	reply(t, w, page)
}

func (f *reviewFixture) create(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	f.creates++
	if f.late != nil {
		f.reviews = append(f.reviews, *f.late)
		f.late = nil
	}
	for _, item := range f.reviews {
		if item.User.ID == testReviewBot && item.State == "PENDING" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			reply(t, w, map[string]any{"errors": []map[string]string{{"message": pendingRefusal}}})
			return
		}
	}
	var payload struct {
		fakeReview
		Event json.RawMessage
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Event != nil || payload.Head != testReviewHead {
		t.Errorf("invalid pending review create with commit %q and event %s: %v", payload.Head, payload.Event, err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	item := payload.fakeReview
	item.ID = 100 + int64(f.creates)
	item.User.ID = testReviewBot
	item.State = "PENDING"
	f.reviews = append(f.reviews, item)
	if f.loseCreate {
		f.loseCreate = false
		dropReviewResponse(t, w)
		return
	}
	reply(t, w, item)
}

func (f *reviewFixture) byID(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	number, suffix, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, testReviewsPath+"/"), "/")
	id, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		t.Errorf("bad review ID in %s", r.URL)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for index, item := range f.reviews {
		if item.ID != id {
			continue
		}
		switch {
		case r.Method == http.MethodGet && suffix == "":
			f.stateReads = append(f.stateReads, id)
			reply(t, w, item)
		case r.Method == http.MethodPost && suffix == "events" && item.State == "PENDING" && item.User.ID == testReviewBot:
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload) != 1 || payload["event"] != "COMMENT" {
				t.Errorf("invalid review event payload: %v, %v", payload, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.submits = append(f.submits, id)
			f.reviews[index].State = "COMMENTED"
			if f.loseSubmit {
				f.loseSubmit = false
				dropReviewResponse(t, w)
				return
			}
			reply(t, w, f.reviews[index])
		case r.Method == http.MethodDelete && suffix == "" && item.State == "PENDING" && item.User.ID == testReviewBot:
			f.deletes = append(f.deletes, id)
			f.reviews = slices.Delete(f.reviews, index, index+1)
			reply(t, w, item)
		default:
			t.Errorf("invalid operation on review %d in state %s: %s %s", id, item.State, r.Method, r.URL)
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		return
	}
	http.NotFound(w, r)
}

func dropReviewResponse(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Errorf("drop response: %v", err)
		return
	}
	_ = conn.Close()
}

func (f *reviewFixture) step(t *testing.T, now time.Time, attempt string, output ReviewOutput) (Progress, error) {
	t.Helper()
	key := ReviewKey(testReviewPR, attempt)
	record, ok := f.progress[key]
	if !ok {
		record = ReviewRecord{Head: testReviewHead, Plan: "plan-a"}
	}
	return f.KeepReview(t.Context(), now, testReviewPrefix, testReviewPR, attempt, output, &record, Scope{
		Save: func(context.Context) error {
			if record.Head != testReviewHead || record.Plan != "plan-a" {
				t.Fatalf("review record lost its input identity: %+v", record)
			}
			f.progress[key] = record
			return nil
		},
		Checkpointed: func(_ context.Context, kind, key string) (int64, time.Time, bool, error) {
			record := f.progress[key].Create
			return record.ObjectID, record.IntentAt, kind == "review" && record.ObjectID != 0, nil
		},
		Retired: func(_ context.Context, _, _ string, id int64, _ time.Duration) error {
			f.retired = append(f.retired, id)
			return nil
		},
	})
}

func (f *reviewFixture) advance(t *testing.T, now time.Time, attempt string, output ReviewOutput) Progress {
	t.Helper()
	p, err := f.step(t, now, attempt, output)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *reviewFixture) record(attempt string) ReviewRecord {
	return f.progress[ReviewKey(testReviewPR, attempt)]
}

func seedReview(id int64, user int, state, attempt string) fakeReview {
	item := fakeReview{
		ID:       id,
		State:    state,
		Head:     testReviewHead,
		Body:     "Earlier body",
		Comments: []reviewComment{{Path: "src/live.go", Line: 10, Side: "RIGHT", Body: "Earlier comment"}},
	}
	item.User.ID = user
	if attempt != "" {
		item.Body += "\n\n" + issues.Marker(testReviewPrefix, "review", ReviewKey(testReviewPR, attempt))
	}
	return item
}

func reviewLocation(t *testing.T, path string, line int) field.Location {
	t.Helper()
	at, err := field.NewLocation(path, line, func(string) (int, bool) { return 100, true })
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func reviewProse(t *testing.T, s string) field.Prose {
	t.Helper()
	value, err := field.NewProse(s, field.ProseCap)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// Reject targeting the current head, treating a deletion-only hunk as lines
// on the right, or accepting a file without a patch as an inline destination.
func TestKeepReviewPostsOneJudgedReview(t *testing.T) {
	f := newReviewFixture(t)
	message := reviewProse(t, "@alice fixes #42 <!-- hidden -->")
	wanted := ReviewOutput{
		Verdict: review.Changes,
		Risky:   true,
		Summary: reviewProse(t, "Review summary"),
		Findings: []ReviewFinding{
			{Disposition: review.Nit, At: reviewLocation(t, "src/live.go", 10), Effect: message},
			{Disposition: review.Nit, At: reviewLocation(t, "src/live.go", 51), Effect: message},
			{Disposition: review.Block, At: reviewLocation(t, "src/no-patch", 1)},
			{Disposition: review.Block, At: reviewLocation(t, "src/live.go", 59)},
			{Disposition: review.FollowUp, At: reviewLocation(t, "src/`strange\nname", 1)},
		},
	}
	if p := f.advance(t, f.now, "first", wanted); !p.Done || p.After != 0 {
		t.Fatalf("review progress = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != 1 || len(f.reviews) != 1 || !slices.Equal(f.submits, []int64{101}) || !slices.Equal(f.stateReads, []int64{101}) {
		t.Fatalf("review operations = %d creates, %d reviews, reads %v and submits %v", f.creates, len(f.reviews), f.stateReads, f.submits)
	}
	got := f.reviews[0]
	key, ok := issues.MarkerKey(got.Body, testReviewPrefix, "review")
	if !ok || key != ReviewKey(testReviewPR, "first") || got.State != "COMMENTED" || !f.record("first").Submitted {
		t.Fatalf("posted review = %+v, key = %q", got, key)
	}
	requireReviewOrder(t, got.Body, "Review verdict: changes (risky)", "Review summary", "Finding 3 (block)", "`src/no-patch:1`",
		"Finding 2 (nit)", "`src/live.go:51`", "Finding 5 (follow-up)", field.CodeSpan(strconv.Quote("src/`strange\nname")+":1"), "<!-- seter:review")
	if len(got.Comments) != 2 || got.Comments[0].Line != 59 || got.Comments[1].Line != 10 ||
		got.Comments[1].Path != "src/live.go" || got.Comments[1].Side != "RIGHT" {
		t.Fatalf("inline comments = %+v", got.Comments)
	}
	for _, body := range []string{got.Body, got.Comments[1].Body} {
		if !strings.Contains(body, "@\u200balice fixes \u200b#42 &lt;!-- hidden -->") ||
			strings.Contains(body, "@alice") || field.HasClosingReference(body) || strings.Contains(body, "<!-- hidden") {
			t.Fatalf("finding text was not neutralised: %q", body)
		}
	}
}

func requireReviewOrder(t *testing.T, body string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		_, rest, found := strings.Cut(body, part)
		if !found {
			t.Fatalf("missing or out of order: %q", part)
		}
		body = rest
	}
}

// Reject adopting a different author's marker or creating again when the
// review is pending on a later page after the response went missing.
func TestKeepReviewAdoptsLostCreate(t *testing.T) {
	f := newReviewFixture(t)
	f.reviews = []fakeReview{seedReview(80, 42, "COMMENTED", "first")}
	f.loseCreate = true
	wanted := ReviewOutput{Verdict: review.Approve}
	if p := f.advance(t, f.now, "first", wanted); p.Done || p.After == 0 {
		t.Fatalf("lost create progress = %+v", p)
	}
	if p := f.advance(t, f.record("first").Create.NextAt, "first", wanted); !p.Done {
		t.Fatalf("pending review progress = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != 1 || f.record("first").Create.ObjectID != 101 || !slices.Equal(f.submits, []int64{101}) {
		t.Fatalf("recovery = %d creates, checkpoint %+v, submits %v", f.creates, f.record("first"), f.submits)
	}
}

// Reject a second submission after the first one took effect but lost its reply.
func TestKeepReviewReadsStateAfterLostSubmit(t *testing.T) {
	f := newReviewFixture(t)
	f.loseSubmit = true
	wanted := ReviewOutput{Verdict: review.Approve}
	if p, err := f.step(t, f.now, "first", wanted); err == nil || p.Done || f.record("first").Submitted {
		t.Fatalf("lost submit = (%+v, %v), record %+v", p, err, f.record("first"))
	}
	if p := f.advance(t, f.now, "first", wanted); !p.Done {
		t.Fatalf("submit recovery progress = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != 1 || !slices.Equal(f.submits, []int64{101}) || !slices.Equal(f.stateReads, []int64{101, 101}) {
		t.Fatalf("submit recovery = %d creates, reads %v and submits %v", f.creates, f.stateReads, f.submits)
	}
}

// Reject overwriting or dropping an earlier review, or recreating an earlier
// attempt's review after a later attempt submitted it.
func TestKeepReviewPreservesEarlierAttempts(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			f := newReviewFixture(t)
			f.loseCreate = pending
			first := ReviewOutput{
				Verdict:  review.Approve,
				Summary:  reviewProse(t, "Earlier result"),
				Findings: []ReviewFinding{{Disposition: review.Nit, At: reviewLocation(t, "src/live.go", 10)}},
			}
			second := ReviewOutput{Verdict: review.Changes, Summary: reviewProse(t, "Later result")}
			if p := f.advance(t, f.now, "first", first); p.Done == pending {
				t.Fatalf("first review progress = %+v", p)
			}
			f.mu.Lock()
			earlier := f.reviews[0]
			f.mu.Unlock()
			if p := f.advance(t, f.now, "second", second); !p.Done {
				t.Fatalf("second review progress = %+v", p)
			}
			if pending {
				if p := f.advance(t, f.record("first").Create.NextAt, "first", first); !p.Done {
					t.Fatalf("first review recovery progress = %+v", p)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			earlier.State = "COMMENTED"
			if f.creates != 2 || !slices.Equal(f.submits, []int64{101, 102}) || len(f.deletes) != 0 ||
				len(f.reviews) != 2 || !reflect.DeepEqual(f.reviews[0], earlier) || f.record("first").Create.ObjectID != 101 ||
				!strings.Contains(f.reviews[1].Body, "Later result") {
				t.Fatalf("review rounds: creates %d, submits %v, deletes %v, reviews %+v", f.creates, f.submits, f.deletes, f.reviews)
			}
		})
	}
}

// Reject treating a shared pending refusal as proof that this create landed.
func TestKeepReviewRetriesSharedRefusalAfterObservation(t *testing.T) {
	f := newReviewFixture(t)
	late := seedReview(80, testReviewBot, "PENDING", "first")
	f.late = &late
	wanted := ReviewOutput{Verdict: review.Approve}
	if p := f.advance(t, f.now, "second", wanted); p.Done || p.After == 0 {
		t.Fatalf("shared refusal progress = %+v", p)
	}
	for range 4 {
		if p := f.advance(t, f.record("second").Create.NextAt, "second", wanted); p.Done || p.After == 0 {
			t.Fatalf("observation progress = %+v", p)
		}
	}
	if p := f.advance(t, f.record("second").Create.NextAt, "second", wanted); !p.Done || p.After == 0 {
		t.Fatalf("progress after window = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != 2 || len(f.deletes) != 0 || !slices.Equal(f.submits, []int64{80, 102}) || f.record("second").Create.ObjectID != 102 {
		t.Fatalf("shared refusal recovery = %d creates, submits %v, deletes %v, checkpoint %+v", f.creates, f.submits, f.deletes, f.record("second"))
	}
}

// Reject deleting a pending review without evidence that its key was
// checkpointed to a different review.
func TestKeepReviewRetiresOnlyStrays(t *testing.T) {
	f := newReviewFixture(t)
	unmarked := seedReview(80, testReviewBot, "PENDING", "")
	f.reviews = []fakeReview{unmarked}
	wanted := ReviewOutput{Verdict: review.Approve}
	if p := f.advance(t, f.now, "first", wanted); !p.Done {
		t.Fatalf("creation with unmarked pending review = %+v", p)
	}
	f.mu.Lock()
	f.reviews = append(f.reviews, seedReview(81, testReviewBot, "PENDING", "first"))
	f.mu.Unlock()
	if p := f.advance(t, f.now, "second", wanted); !p.Done {
		t.Fatalf("creation with stray pending review = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	unmarked.State = "COMMENTED"
	if !slices.Equal(f.deletes, []int64{81}) || !slices.Equal(f.retired, f.deletes) ||
		!slices.Equal(f.submits, []int64{80, 101, 102}) || !reflect.DeepEqual(f.reviews[0], unmarked) {
		t.Fatalf("settling = submits %v, deletes %v, retires %v, first review %+v", f.submits, f.deletes, f.retired, f.reviews[0])
	}
}

// Reject saving an intent before the reads that prepare the create.
func TestKeepReviewPreparationFailureDoesNotSave(t *testing.T) {
	for _, path := range []string{"/repos/o/r/compare/release/main..." + testReviewHead, testReviewsPath} {
		t.Run(path, func(t *testing.T) {
			f := newReviewFixture(t)
			f.failRead = path
			if _, err := f.step(t, f.now, "first", ReviewOutput{Verdict: review.Approve}); err == nil || len(f.progress) != 0 {
				t.Fatalf("failed preparation: error %v, saved records %+v", err, f.progress)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.creates != 0 {
				t.Fatalf("creates after failed preparation: %d", f.creates)
			}
		})
	}
}

// Reject byte overflow, partial values, and letting a non-blocking finding
// use space needed by a blocking finding.
func TestKeepReviewFitsBodyAndInlineFindings(t *testing.T) {
	f := newReviewFixture(t)
	effect := strings.Repeat("🦀", field.ProseCap)
	onMain := strings.Repeat("🦔", field.ProseCap)
	evidence := strings.Repeat("🦉", field.ProseCap)
	at := reviewLocation(t, "src/live.go", 10)
	offDiff := reviewLocation(t, "src/no-patch", 1)
	block := ReviewFinding{
		Disposition: review.Block,
		At:          at,
		Effect:      reviewProse(t, effect),
		OnMain:      reviewProse(t, onMain),
		Evidence:    reviewProse(t, evidence),
	}
	for i := range 10 {
		path := strings.Repeat("long-nested-directory/", 115) + strconv.Itoa(i)
		block.Elsewhere = append(block.Elsewhere, reviewLocation(t, path, 1))
	}
	offDiffBlock := block
	offDiffBlock.At, offDiffBlock.Elsewhere = offDiff, nil
	wanted := ReviewOutput{
		Verdict: review.Changes,
		Summary: reviewProse(t, strings.Repeat("🐦", field.ProseCap)),
		Findings: []ReviewFinding{
			{Disposition: review.Nit, At: offDiff, Effect: reviewProse(t, effect)},
			{Disposition: review.Nit, At: at, Effect: reviewProse(t, evidence)},
			offDiffBlock,
			block,
		},
	}
	if p := f.advance(t, f.now, "first", wanted); !p.Done {
		t.Fatalf("posting large review = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.reviews[0]
	if len(got.Body) > TextLimit || len(got.Comments) != 2 ||
		len(got.Comments[0].Body) > TextLimit || !strings.HasPrefix(got.Comments[0].Body, "### Finding 4 (block)") {
		t.Fatalf("body bytes = %d, inline comments = %d", len(got.Body), len(got.Comments))
	}
	requireReviewOrder(t, got.Body, "Finding 3 (block)", effect, onMain, evidence, "Finding 1 (nit)", "Left out: Effect.")
	inline := got.Comments[0].Body
	if !strings.Contains(inline, "Left out: Evidence.") || strings.Contains(inline, "🦉") ||
		strings.Count(inline, "🦀") != field.ProseCap || strings.Count(inline, "🦔") != field.ProseCap {
		t.Fatal("oversized inline evidence was not omitted whole")
	}
	key, ok := issues.MarkerKey(got.Body, testReviewPrefix, "review")
	if !ok || key != ReviewKey(testReviewPR, "first") {
		t.Fatal("large review lost its marker")
	}
}

// A value that fits by itself can still exceed the budget once the footer
// and the other findings' reserved text are present.
func TestFitReviewTextReservesMarkerAndOmissions(t *testing.T) {
	marker := "\n\n" + issues.Marker(testReviewPrefix, "review", ReviewKey(testReviewPR, "first"))
	start := "Review verdict: changes (ordinary)"
	heading := "### Finding 1 (block)"
	label := "**Effect**\n\n"
	prefix := start + "\n\n" + heading + "\n\n" + label
	atLimit := strings.Repeat("🦀", (TextLimit-len(prefix)-len(marker))/4)
	atLimit += strings.Repeat("x", TextLimit-len(prefix)-len(marker)-len(atLimit))
	for _, test := range []struct {
		name, value, want string
	}{
		{"exact fit", atLimit, prefix + atLimit + marker},
		{"one byte over", atLimit + "x", start + "\n\n" + heading + "\n\nLeft out: Effect." + marker},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := reviewSection{heading: heading}
			s.add("Effect", test.value)
			got := fitReviewText(start, marker, []reviewSection{s})
			if got != test.want {
				t.Fatalf("fit returned %d bytes, want %d bytes", len(got), len(test.want))
			}
		})
	}
}

func TestRenderReviewRejectsUnknownVerdictAndDisposition(t *testing.T) {
	for _, output := range []ReviewOutput{
		{Verdict: "unknown"},
		{Verdict: review.Approve, Findings: []ReviewFinding{{Disposition: "unknown"}}},
	} {
		if _, _, err := renderReview(output, nil, "marker"); err == nil {
			t.Fatalf("render accepted %+v", output)
		}
	}
}

// Reserving every edit's omission label can overflow even with all
// values omitted. The last whole findings must be dropped before fitting.
func TestKeepReviewDropsWholeSectionsForMaximumEdits(t *testing.T) {
	f := newReviewFixture(t)
	at := reviewLocation(t, "src/no-patch", 1)
	tabbed, err := field.NewEditLine("\treturn "+strings.Repeat("x", field.LineCap), field.ProseCap)
	if err != nil {
		t.Fatal(err)
	}
	edit := ReviewLineEdit{At: at, Before: &tabbed, Replace: make([]field.EditLine, 20)}
	for i := range edit.Replace {
		edit.Replace[i] = tabbed
	}
	finding := ReviewFinding{Disposition: review.Nit, At: at, Edit: make([]ReviewLineEdit, 20)}
	for i := range finding.Edit {
		finding.Edit[i] = edit
	}
	output := ReviewOutput{
		Verdict:  review.Approve,
		Summary:  reviewProse(t, "Review summary."),
		Findings: make([]ReviewFinding, 30),
		FollowUps: []ReviewFollowUp{
			{Finding: 1},
			{Finding: 2, With: []int{3}, SplitFrom: []int{4}},
			{Finding: 3, With: []int{2}, SplitFrom: []int{4}},
			{Finding: 4, SplitFrom: []int{2, 3}},
			{Finding: 5, Duplicate: 3},
			{Finding: 6, DuplicateIssue: 123},
			{Finding: 7, DuplicateKey: "parser-metrics"},
		},
	}
	for i := range output.Findings {
		output.Findings[i] = finding
	}
	for _, followup := range output.FollowUps {
		output.Findings[followup.Finding-1] = ReviewFinding{Disposition: review.FollowUp, At: at}
	}
	if p := f.advance(t, f.now, "large", output); !p.Done {
		t.Fatalf("posting maximum edit lists = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	body := f.reviews[0].Body
	requireReviewOrder(t, body, "Review summary.", "### Follow-ups on merge",
		"**Finding 1**\n\nWill be filed on its own.",
		"**Finding 2**\n\nWill be filed in one issue with finding 3. Split from finding 4 to fit the issue body limit.",
		"**Finding 4**\n\nWill be filed on its own. Split from finding 2, finding 3 to fit the issue body limit.",
		"**Finding 5**\n\nWill not be filed because it duplicates finding 3.",
		"**Finding 6**\n\nWill not be filed while #123 is open because it covers the same work.",
		"**Finding 7**\n\nWill not be filed because it duplicates the author's follow-up "+field.CodeSpan("parser-metrics")+".",
		"### Finding 1 (follow-up)", "Sections left out: Finding")
	if len(body) > TextLimit || !strings.Contains(body, "Sections left out: Finding") ||
		!strings.Contains(body, "Finding 30 (nit).") || strings.Contains(body, "### Finding 30") ||
		!strings.Contains(body, tabbed.Markdown()) {
		t.Fatalf("review body of %d bytes failed to retain a tabbed edit and name the omitted findings", len(body))
	}
	if key, ok := issues.MarkerKey(body, testReviewPrefix, "review"); !ok || key != ReviewKey(testReviewPR, "large") {
		t.Fatal("truncated review lost its marker")
	}
}

// Refuted findings keep the reviewer's numbering and appear in the body
// even when their locations would otherwise receive inline comments.
func TestKeepReviewRendersRefutedFindingOnlyInBody(t *testing.T) {
	f := newReviewFixture(t)
	live := reviewLocation(t, "src/live.go", 10)
	offDiff := reviewLocation(t, "src/no-patch", 1)
	reason, err := field.NewLine("The caller accepts empty input.", field.LineCap)
	if err != nil {
		t.Fatal(err)
	}
	output := ReviewOutput{
		Verdict:      review.Changes,
		Summary:      reviewProse(t, "Review summary."),
		OpenDecision: reviewProse(t, "Open question."),
		Findings: []ReviewFinding{
			{Disposition: review.Block, At: offDiff},
			{Refuted: true, At: live, Reason: reason},
			{Disposition: review.FollowUp, At: offDiff, Capped: true},
		},
	}
	if p := f.advance(t, f.now, "refuted", output); !p.Done {
		t.Fatalf("posting a refuted finding = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.reviews[0]
	if len(got.Comments) != 0 {
		t.Fatalf("refuted finding posted inline: %+v", got.Comments)
	}
	requireReviewOrder(t, got.Body, "Review summary.", "Open question.", "Finding 1 (block)", "Did not hold", "Finding 2", "src/live.go:10",
		reason.Markdown(), "Finding 3 (follow-up)", "not on a line added since the earlier review")
}

// An empty quote replaces or deletes a blank line. A missing quote inserts
// after the line, even when the replacement text is the same.
func TestKeepReviewRendersBlankLineEdits(t *testing.T) {
	f := newReviewFixture(t)
	at := reviewLocation(t, "src/no-patch", 1)
	blank, err := field.NewEditLine("", field.ProseCap)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := field.NewEditLine("// note", field.ProseCap)
	if err != nil {
		t.Fatal(err)
	}
	output := ReviewOutput{
		Verdict: review.Approve,
		Findings: []ReviewFinding{{
			Disposition: review.Nit,
			At:          at,
			Edit: []ReviewLineEdit{
				{At: at, Replace: []field.EditLine{replacement}},
				{At: at, Before: &blank, Replace: []field.EditLine{replacement}},
				{At: at, Before: &blank},
			},
		}},
	}
	if p := f.advance(t, f.now, "blank-edits", output); !p.Done {
		t.Fatalf("posting edits = %+v", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	body := f.reviews[0].Body
	requireReviewOrder(t, body, "Edit 1 location", "Edit 1 replacement line 1",
		"Edit 2 location", "Edit 2 before", "Blank line.", "Edit 2 replacement line 1",
		"Edit 3 location", "Edit 3 before", "Blank line.")
	if strings.Contains(body, "Edit 1 before") || strings.Contains(body, "Edit 3 replacement") {
		t.Fatalf("insert or deletion rendered as a replacement: %s", body)
	}
}
