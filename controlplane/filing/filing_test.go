package filing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

// Rejects trusting either App authorship or a marker alone, and treating a
// marker in the middle of the body or a malformed footer as valid.
func TestLoopOrigin(t *testing.T) {
	const app = 42
	const key = "90/gateway"
	const body = "Issue body."
	footer := body + "\n\n" + issues.Marker(issues.ToolPrefix, OriginKind, key)
	malformed := body + "\n\n<!-- " + issues.ToolPrefix + ":" + OriginKind + " !!! -->"
	for _, tc := range []struct {
		name   string
		author int64
		body   string
		key    string
		ok     bool
	}{
		{"App footer", app, footer, key, true},
		{"other author", 7, footer, "", false},
		{"marker before more text", app, footer + "\n\nMore text.", "", false},
		{"no marker", app, body, "", false},
		{"malformed payload", app, malformed, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := github.Issue{Author: github.Actor{ID: tc.author}, Body: tc.body}
			if key, ok := LoopOrigin(issue, app); key != tc.key || ok != tc.ok {
				t.Errorf("LoopOrigin = (%q, %t), want (%q, %t)", key, ok, tc.key, tc.ok)
			}
		})
	}
}

// Rejects a writer and parser that disagree and a parser that accepts
// malformed sources or draft keys.
func TestOriginMarkerKeyRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		batchID, key string
		source       int
	}{
		{"90", "gateway", 90},
		{"1", "draft-2", 1},
		{"12345", strings.Repeat("a", 64), 12345},
		{"7-investigation-id", strings.Repeat("a", 64), 7},
	} {
		marker := originMarkerKey(tc.batchID, tc.key)
		batchID, key, source, ok := parseOriginMarkerKey(marker)
		if !ok || batchID != tc.batchID || key != tc.key || source != tc.source {
			t.Errorf("parseOriginMarkerKey(%q) = (%q, %q, %d, %t), want (%q, %q, %d, true)",
				marker, batchID, key, source, ok, tc.batchID, tc.key, tc.source)
		}
	}
	for _, marker := range []string{
		"",
		"gateway",
		"/gateway",
		"90/",
		"x/gateway",
		"090/gateway",
		"0/gateway",
		"-90/gateway",
		"+90/gateway",
		"90/Bad Key",
		"90/a/b",
		"07-investigation/gateway",
		"7-/gateway",
		"7-investigation id/gateway",
		"7-id/part/gateway",
		"90/" + strings.Repeat("a", 65),
	} {
		if _, _, _, ok := parseOriginMarkerKey(marker); ok {
			t.Errorf("parseOriginMarkerKey(%q) accepted a malformed marker", marker)
		}
	}
}

// Rejects a closed match only when its App-authored origin identifies the
// same spike. A malformed batch ID must not turn a resemblance into a refusal.
func TestSpikeFilingChecksClosedMatchOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin string
		state  State
	}{
		{"07/gateway", Filed},
		{"7-/gateway", Filed},
		{"8-earlier-attempt/gateway", Filed},
		{"7/gateway", Held},
		{"7-earlier-attempt/gateway", Held},
	} {
		t.Run(tc.origin, func(t *testing.T) {
			f := setup(t, 0)
			draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop when the deadline expires.")
			f.seed(21, draft, appID, f.now.Add(-time.Hour))
			f.api.Mu.Lock()
			f.issue(21).Body += "\n\n" + issues.Marker(issues.ToolPrefix, OriginKind, tc.origin)
			f.api.Mu.Unlock()
			b := Batch{Source: home, Home: home, Investigation: "current-attempt", Drafts: []Draft{draft}}
			got, _ := f.until(b, func(result Result) bool { return result.State == Filed || result.State == Held })
			if got.State != tc.state {
				t.Fatalf("state = %s, want %s", got.State, tc.state)
			}
			if tc.state == Filed && !slices.Equal(got.Issues, []int{100}) {
				t.Fatalf("standing issues = %v, want [100]", got.Issues)
			}
		})
	}
}

// Rejects filing without labels on the create, using the home as parent,
// accepting an unseen link, and restoring a parent removed after settlement.
func TestFilesOrderedBatchAndSettlesParents(t *testing.T) {
	f := setup(t, 0)
	first := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop when the deadline expires.")
	first.Kind = "design"
	first.Areas = []string{"core", "missing"}
	second := makeDraft(t, "disk", "Disk allocation", "The backing volume reclaims unused blocks.")
	second.Defect = true
	b := batch(first, second)

	f.api.Mu.Lock()
	f.api.HideParent = true
	f.api.Mu.Unlock()
	result, _, err := f.filer.File(t.Context(), b)
	if err == nil || result.State == Filed {
		t.Fatalf("unobserved parent counted as filed: %+v, %v", result, err)
	}
	f.api.Mu.Lock()
	f.api.HideParent = false
	f.api.Mu.Unlock()

	for range 2 {
		result, after := f.file(b)
		if result.State != Filed || !slices.Equal(result.Issues, []int{100, 101}) || after != 0 {
			t.Fatalf("File = %+v, %s", result, after)
		}
	}

	f.api.Mu.Lock()
	want := []string{"issue", "issue", "parent-100", "parent-100", "parent-101"}
	if !slices.Equal(f.api.Writes, want) {
		t.Errorf("writes = %v, want %v", f.api.Writes, want)
	}
	for i, wantLabels := range [][]string{{"design", "area/Core"}, {"bug"}} {
		got, draft := f.api.Created[i], b.Drafts[i]
		key, ok := issues.MarkerKey(got.Body, issues.ToolPrefix, OriginKind)
		if !ok || key != fmt.Sprintf("%d/%s", source, draft.Key) ||
			got.Title != draft.Title.Markdown() || !slices.Equal(got.Labels, wantLabels) ||
			f.api.Parents[got.Number] != (github.IssueRef{Number: epic, Repository: testRepo}) {
			t.Errorf("created %+v, marker %q, parent %+v", got, key, f.api.Parents[got.Number])
		}
	}
	delete(f.api.Parents, 100)
	f.api.Mu.Unlock()

	f.reopen(0)
	f.file(b)
	f.api.Mu.Lock()
	if _, exists := f.api.Parents[100]; exists || len(f.api.Writes) != len(want) {
		t.Errorf("settled parent was restored: %v", f.api.Writes)
	}
	f.api.Mu.Unlock()

	events, err := f.store.Events(t.Context(), controlplane.Key{Kind: controlplane.Filing, ID: "90"})
	if err != nil || !slices.ContainsFunc(events, func(e controlplane.Event) bool {
		return strings.Contains(e.Cause, "dropped unknown areas") && strings.Contains(e.Cause, "missing")
	}) {
		t.Fatalf("dropped area was not recorded: %+v, %v", events, err)
	}
}

// Rejects using the last GitHub response as the only record of a side effect.
func TestFilingRecoversEachWriteAcrossRestart(t *testing.T) {
	for _, write := range []string{"issue", "comment-21", "parent-100", "parent-101"} {
		t.Run(write, func(t *testing.T) {
			f := setup(t, 0)
			first := makeDraft(t, "allocate", "Allocate stripes", "Arrange disk sectors into parity stripes.")
			match := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop when the deadline expires.")
			last := makeDraft(t, "archive", "Archive log entries", "Compress rotated journal files.")
			f.seed(21, match, 1, time.Time{})
			b := batch(first, match, last)
			restore := f.failSaveAfter(write, "filings")
			_, _, err := f.filer.File(t.Context(), b)
			if err == nil || !strings.Contains(err.Error(), "lost save") {
				t.Fatalf("expected a failed save after %s, got %v", write, err)
			}
			restore()
			result, _ := f.until(b, filed)
			f.file(b)
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if !slices.Equal(result.Issues, []int{100, 21, 101}) ||
				!slices.Equal(f.api.Writes, []string{"issue", "comment-21", "issue", "parent-100", "parent-101"}) {
				t.Errorf("result = %+v, writes = %v", result, f.api.Writes)
			}
		})
	}
}

// Rejects scoring again after the first plan is durable and applying the
// family exemption to a strong match already under the default parent.
func TestSavedOpenMatchSurvivesIssueClosing(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "gateway", "Gateway request timeout", "HTTP gateway requests stop when the gateway deadline expires.")
	existing := makeDraft(t, "existing", "Gateway request timeout handling", "HTTP gateway requests stop after the gateway deadline expires.")
	f.seed(21, existing, 1, time.Time{})
	f.api.Mu.Lock()
	f.api.Parents[21] = github.IssueRef{Number: epic, Repository: testRepo}
	f.api.Mu.Unlock()
	b := batch(draft)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unsubscribe := f.store.Subscribe(func(key controlplane.Key) {
		if key.Kind == controlplane.Filing {
			cancel()
		}
	})
	_, _, err := f.filer.File(ctx, b)
	unsubscribe()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interruption after deciding: %v", err)
	}

	f.api.Mu.Lock()
	f.issue(21).State, f.issue(21).ClosedAt = "CLOSED", f.now
	f.api.Mu.Unlock()
	f.reopen(0)
	result, _ := f.until(b, filed)
	f.file(b)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	comments := f.api.Comments[21]
	if !slices.Equal(result.Issues, []int{21}) || !slices.Equal(f.api.Writes, []string{"comment-21"}) ||
		f.api.CorpusScans != 2 || len(comments) != 1 || !strings.Contains(comments[0].Body, draft.Body.Markdown()) {
		t.Fatalf("result %+v, writes %v, corpus scans %d, comments %+v", result, f.api.Writes, f.api.CorpusScans, comments)
	}
	if key, ok := issues.MarkerKey(comments[0].Body, issues.ToolPrefix, draftKind); !ok || key != "90/gateway" {
		t.Errorf("draft comment marker = %q, %v", key, ok)
	}
}

type zeroAppSource struct {
	*github.Client
}

func (zeroAppSource) AppAccountID(context.Context) (int64, error) { return 0, nil }

// Rejects a filing lookup that treats a zero, error-free App ID as an empty
// comment list, which would permit another comment POST.
func TestMatchedDraftLookupRequiresAppIdentity(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	f.seed(21, draft, 1, time.Time{})
	f.filer.comments = zeroAppSource{Client: f.filer.gh}
	rec := &draftRecord{
		Match:  21,
		Create: github.KeyedCreate{IntentAt: f.now.Add(-5 * time.Minute), Unknown: true, EmptyLookups: 4},
	}
	p := pass{
		filer:  f.filer,
		batch:  batch(draft),
		now:    f.now,
		key:    controlplane.Key{Kind: controlplane.Filing, ID: "90"},
		record: record{Drafts: map[string]*draftRecord{draft.Key: rec}},
	}
	if err := p.save(t.Context(), Filing, "resume unconfirmed comment"); err != nil {
		t.Fatal(err)
	}
	f.api.Mu.Lock()
	f.api.Comments[21] = []testComment{{
		ID:       1,
		AuthorID: appID,
		Body:     issues.Marker(issues.ToolPrefix, draftKind, p.markerKey(draft.Key)),
	}}
	f.api.NextComment = 1
	f.api.Mu.Unlock()

	if _, err := p.writeDraft(t.Context(), draft, rec); err == nil || !strings.Contains(err.Error(), "missing App account ID") {
		t.Errorf("lookup with missing App ID = %v", err)
	}
	if rec.Create.ObjectID != 0 {
		t.Errorf("checkpoint without App identity = %d", rec.Create.ObjectID)
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if len(f.api.Writes) != 0 {
		t.Errorf("writes without App identity = %v", f.api.Writes)
	}
}

// Rejects letting a closed task fall out of intake, treating a recent
// update as a recent close, or preferring a closed match to an open duplicate.
func TestIntakeUsesAdmittedOpenAndRecentlyClosedIssues(t *testing.T) {
	for _, tt := range []struct {
		name          string
		recent, open  bool
		want          int
		wantResembles bool
	}{
		{name: "recent closed task", recent: true, want: 100, wantResembles: true},
		{name: "old closed task and withheld open", want: 100},
		{name: "open duplicate wins", recent: true, open: true, want: 24},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := setup(t, 0)
			draft := makeDraft(t, "gateway", "Gateway request timeout", "HTTP gateway requests stop when the gateway deadline expires.")
			f.seed(21, draft, 1, f.now.Add(-31*24*time.Hour))
			f.seed(22, draft, 2, time.Time{})
			if tt.recent {
				f.seed(23, draft, 1, f.now.Add(-24*time.Hour))
			}
			if tt.open {
				neighbor := makeDraft(t, "neighbor", "Gateway request timeout handling", "HTTP gateway requests stop after the gateway deadline expires.")
				f.seed(24, neighbor, 1, time.Time{})
			}
			result, _ := f.until(batch(draft), filed)
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if !slices.Equal(result.Issues, []int{tt.want}) {
				t.Fatalf("result = %+v, writes = %v", result, f.api.Writes)
			}
			if tt.open {
				if !slices.Equal(f.api.Writes, []string{"comment-24"}) {
					t.Errorf("open match writes = %v", f.api.Writes)
				}
				return
			}
			body := f.api.Created[0].Body
			if strings.Contains(body, "#21") || strings.Contains(body, "#22") ||
				strings.Contains(body, "Resembles closed issue #23.") != tt.wantResembles {
				t.Errorf("filed body = %s", body)
			}
		})
	}
}

// Reject an intake match against either the checkpoint with an edited body
// or an App-marked release issue whose checkpoint is absent.
func TestIntakeSkipsReleaseIssues(t *testing.T) {
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("marker present %t", marked), func(t *testing.T) {
			f := setup(t, 0)
			draft := makeDraft(t, "gateway", "Gateway request timeout", "HTTP gateway requests stop when the gateway deadline expires.")
			f.seed(21, draft, appID, time.Time{})
			if marked {
				f.api.Mu.Lock()
				f.issue(21).Body += "\n\n" + issues.Marker(issues.ToolPrefix, "release-issue", "4-0")
				f.api.Mu.Unlock()
			} else {
				rec := release.Record{Key: "4-0", Milestone: 4, Issue: github.KeyedCreate{ObjectID: 21}}
				data, err := json.Marshal(rec)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: rec.Key}, controlplane.Change{
					Phase: string(release.Planning),
					Data:  data,
					Cause: "release issue checkpointed",
				}); err != nil {
					t.Fatal(err)
				}
			}
			result, _ := f.until(batch(draft), filed)
			if !slices.Equal(result.Issues, []int{100}) {
				t.Fatalf("draft resolved to an existing issue: %+v", result)
			}
		})
	}
}

// Rejects treating the source, home, default parent, or another batch draft
// as the issue that stands for a follow-up.
func TestIntakeLeavesOutBatchAndItsSource(t *testing.T) {
	f := setup(t, 0)
	first := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	second := first
	second.Key = "another-gateway"
	third := makeDraft(t, "storage", "Storage reclaim", "Allocated blocks return to the free list.")
	fourth := makeDraft(t, "network", "Network lease", "DHCP renewals preserve the address.")
	f.seed(source, first, 1, time.Time{})
	f.seed(home, third, 1, time.Time{})
	f.seed(epic, fourth, 1, time.Time{})
	result, _ := f.until(batch(first, second, third, fourth), filed)
	if !slices.Equal(result.Issues, []int{100, 101, 102, 103}) {
		t.Fatalf("result = %+v", result)
	}
}

// Rejects overwriting an intervening parent in another repository.
func TestFilingKeepsMovedParent(t *testing.T) {
	f := setup(t, 0)
	f.api.Mu.Lock()
	f.api.AfterWrite = func(write string) {
		if write == "issue" {
			f.api.Parents[100] = github.IssueRef{Number: 55, Repository: "o/elsewhere"}
		}
	}
	f.api.Mu.Unlock()
	f.until(batch(makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")), filed)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(f.api.Writes, []string{"issue"}) || f.api.Parents[100].Repository != "o/elsewhere" {
		t.Errorf("unexpected writes or parent: %v, %+v", f.api.Writes, f.api.Parents[100])
	}
}

// Rejects ignoring valid supplied decisions or publishing an invalid reason.
func TestFilingDecisionsUseTypedReasons(t *testing.T) {
	for _, reason := range []string{"@owner tracks a separate shutdown deadline.", "Invalid\nsecond line."} {
		t.Run(reason, func(t *testing.T) {
			f := setup(t, 0)
			draft := makeDraft(t, "gateway", "Gateway request timeout", "HTTP gateway requests stop when the gateway deadline expires.")
			existing := makeDraft(t, "existing", "Gateway request timeout handling", "HTTP gateway requests stop after the gateway deadline expires.")
			f.seed(21, existing, 1, time.Time{})
			draft.Decisions = []issues.Decision{{Number: 21, Choice: issues.ChoiceDistinct, Reason: reason}}
			result, _ := f.until(batch(draft), filed)
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if strings.Contains(reason, "\n") {
				if !slices.Equal(result.Issues, []int{21}) {
					t.Fatalf("invalid reason did not fall back to duplicate: %+v", result)
				}
				return
			}
			if !slices.Equal(result.Issues, []int{100}) || !strings.Contains(f.api.Created[0].Body, "Distinct from #21. "+field.Neutralise(reason)) {
				t.Fatalf("valid distinct decision was lost: %+v, %+v", result, f.api.Created)
			}
		})
	}
}

// The checker uses the same configured floor and corpus as filing and
// previewing those matches leaves the batch and GitHub untouched.
func TestStrongOpenIssuesUsesFilingCorpus(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop when the deadline expires.")
	weak := makeDraft(t, "weak", "Gateway timeout", "HTTP requests stop when the deadline expires and retries use the background queue.")
	f.seed(20, draft, 1, time.Time{})
	f.seed(21, weak, 1, time.Time{})
	f.seed(22, draft, 1, f.now.Add(-time.Hour))
	f.seed(23, draft, 2, time.Time{})
	for _, n := range []int{home, epic, source} {
		f.seed(n, draft, 1, time.Time{})
	}
	targetConfig := filingTargetConfig + "\nstrong_floor = 0.95\n"
	if err := f.store.RecordTarget([]byte(targetConfig), "review-config"); err != nil {
		t.Fatal(err)
	}
	matches, err := f.filer.StrongOpenIssues(t.Context(), batch(draft))
	if err != nil || len(matches) != 1 || len(matches[0]) != 1 || matches[0][0].Number != 20 ||
		matches[0][0].Title != draft.Title.Markdown() || matches[0][0].Body != draft.Body.Markdown() {
		t.Fatalf("preview = %+v, error %v; want only the admitted strong open issue #20", matches, err)
	}
	row, err := f.store.Get(t.Context(), controlplane.Key{Kind: controlplane.Filing, ID: batch(draft).id()})
	if err != nil || row.Revision != 0 {
		t.Fatalf("preview saved a batch: %+v, %v", row, err)
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if len(f.api.Writes) != 0 {
		t.Fatalf("preview wrote to GitHub: %v", f.api.Writes)
	}
}
