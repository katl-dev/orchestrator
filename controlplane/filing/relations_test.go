package filing

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

func localIssue(n int) github.IssueRef {
	return github.IssueRef{Number: n, Repository: testRepo}
}

// Rejects creating an epic as an ordinary issue, treating membership as a
// dependency, and repeating a create, type change or link after a lost save.
func TestFilingTypedBatchRecoversRelations(t *testing.T) {
	for _, write := range []string{"type-100", "parent-101", "link-102-100"} {
		t.Run(write, func(t *testing.T) {
			f := setup(t, 0)
			group := makeDraft(t, "storage", "Storage recovery", "Storage survives a controller restart.")
			design := makeDraft(t, "journal", "Journal format", "The journal record layout is decided.")
			consumer := makeDraft(t, "start", "Start replication", "The standby replicates records.")
			group.Kind, group.Parent = "epic", 8
			design.Kind, design.ParentDraft = "design", group.Key
			consumer.After, consumer.BlockedBy, consumer.Blocks = []string{group.Key}, []int{41}, []int{42}
			f.seed(8, group, 1, time.Time{})
			f.seed(41, consumer, 1, time.Time{}) // A named dependency cannot be an intake match.
			f.seed(42, makeDraft(t, "deploy", "Enable deployment", "Deploy to a new region."), 1, time.Time{})
			f.api.Mu.Lock()
			f.issue(8).IssueType = issues.EpicType
			f.api.Mu.Unlock()

			b := batch(group, design, consumer)
			restore := f.failSaveAfter(write, "filings")
			if _, _, err := f.filer.File(t.Context(), b); err == nil || !strings.Contains(err.Error(), "lost save") {
				t.Fatalf("expected a failed save after %s, got %v", write, err)
			}
			restore()
			result, _ := f.until(b, filed)
			f.file(b)

			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			wantLinks := map[int][]github.IssueRef{102: {localIssue(100), localIssue(41)}, 42: {localIssue(102)}}
			wantWrites := []string{"issue", "issue", "issue", "type-100", "parent-100", "parent-101", "parent-102", "link-102-100", "link-102-41", "link-42-102"}
			if !slices.Equal(result.Issues, []int{100, 101, 102}) || !slices.Equal(f.api.Writes, wantWrites) ||
				!reflect.DeepEqual(f.api.Blockers, wantLinks) {
				t.Fatalf("filing = %+v, writes = %v, dependencies = %v", result, f.api.Writes, f.api.Blockers)
			}
			for _, want := range []struct {
				number, parent int
				issueType      string
				label          string
			}{
				{100, 8, issues.EpicType, "kind/epic"},
				{101, 100, "", "design"},
				{102, epic, "", "task"},
			} {
				item := f.issue(want.number)
				if item.IssueType != want.issueType || !slices.Equal(item.Labels, []string{want.label}) ||
					f.api.Parents[item.Number] != localIssue(want.parent) {
					t.Errorf("issue = %+v, parent = %+v, want %+v", *item, f.api.Parents[item.Number], want)
				}
			}
		})
	}
}

// Rejects cross-kind matches, changing a match's parent, inheriting an
// ordinary parent, and resolving a wait to a draft position instead of its issue.
func TestFilingEpicMatchAndOrdinaryParent(t *testing.T) {
	f := setup(t, 0)
	group := makeDraft(t, "group", "Object store recovery", "Restore objects from snapshots.")
	group.Kind = "epic"
	consumer := makeDraft(t, "consumer", "Roll out cache", "The cache replaces local storage.")
	consumer.After = []string{group.Key}
	ordinary := makeDraft(t, "ordinary", "Parallel checksum", "Calculate checksums concurrently.")
	f.seed(8, ordinary, 1, time.Time{})
	f.seed(20, group, 1, time.Time{})
	f.seed(21, group, 1, time.Time{})
	f.api.Mu.Lock()
	f.issue(21).IssueType = issues.EpicType
	f.api.Parents[home] = localIssue(8)
	f.api.Parents[8] = localIssue(epic)
	f.api.Parents[21] = localIssue(epic)
	f.api.Mu.Unlock()

	result, _ := f.until(batch(group, consumer), filed)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(result.Issues, []int{21, 100}) || f.api.Parents[21] != localIssue(epic) ||
		f.api.Parents[100].Number != 0 || !slices.Equal(f.api.Blockers[100], []github.IssueRef{localIssue(21)}) ||
		!slices.Equal(f.api.Writes, []string{"comment-21", "issue", "link-100-21"}) {
		t.Fatalf("filing = %+v, writes = %v, parents = %v, dependencies = %v", result, f.api.Writes, f.api.Parents, f.api.Blockers)
	}
}

// Rejects blindly inheriting an ordinary parent from a legacy filing row.
func TestFilingLegacyOrdinaryParent(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "archive", "Archive diagnostic records", "Store diagnostic records in the archive.")
	f.seed(8, makeDraft(t, "ordinary", "Rotate disks", "Disks are rotated on schedule."), 1, time.Time{})
	f.seed(100, draft, appID, time.Time{})
	b := batch(draft)
	data, err := json.Marshal(record{
		Parent: localIssue(8),
		Drafts: map[string]*draftRecord{draft.Key: {Standing: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Filing, ID: b.id()}, controlplane.Change{
		Phase: string(Filing),
		Data:  data,
		Cause: "seed legacy placement",
	}); err != nil {
		t.Fatal(err)
	}
	f.reopen(0)
	result, _ := f.until(b, filed)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(result.Issues, []int{100}) || len(f.api.Writes) != 0 || f.api.Parents[100].Number != 0 {
		t.Fatalf("legacy filing = %+v, writes = %v, parent = %+v", result, f.api.Writes, f.api.Parents[100])
	}
}

// Rejects using the saved default for new keys from the same source.
func TestFilingNewDraftsReadCurrentDefaultParent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		oldParent   int
		currentEpic bool
		want        github.IssueRef
	}{
		{name: "legacy ordinary parent", oldParent: 8},
		{name: "home moved to another epic", oldParent: epic, currentEpic: true, want: localIssue(8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, 0)
			old := makeDraft(t, "archive", "Archive diagnostic records", "Store diagnostic records in the archive.")
			newDraft := makeDraft(t, "route", "Allocate network routes", "Traffic can reach the new cluster.")
			f.seed(8, makeDraft(t, "group", "Provision test machines", "The test machines are available."), 1, time.Time{})
			f.seed(31, old, appID, time.Time{})
			f.api.Mu.Lock()
			if tc.currentEpic {
				f.issue(8).IssueType = issues.EpicType
			}
			f.api.Parents[home] = localIssue(8)
			f.api.Parents[31] = localIssue(tc.oldParent)
			f.api.Mu.Unlock()

			b := batch(old, newDraft)
			data, err := json.Marshal(record{
				Parent: localIssue(tc.oldParent),
				Drafts: map[string]*draftRecord{old.Key: {Standing: 31, ParentSettled: true}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Filing, ID: b.id()}, controlplane.Change{
				Phase: string(Filed),
				Data:  data,
				Cause: "seed previously filed draft",
			}); err != nil {
				t.Fatal(err)
			}
			f.reopen(0)
			result, _ := f.file(b)
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if result.State != Filed || !slices.Equal(result.Issues, []int{31, 100}) ||
				f.api.Parents[31] != localIssue(tc.oldParent) || f.api.Parents[100] != tc.want {
				t.Fatalf("filing = %+v, parents = %v, writes = %v", result, f.api.Parents, f.api.Writes)
			}
		})
	}
}

// Rejects accepting a type PATCH response without observing the saved type.
func TestFilingRequiresEpicTypeReadBack(t *testing.T) {
	f := setup(t, 0)
	group := makeDraft(t, "group", "Restore archived volumes", "The archived volumes are readable.")
	group.Kind = "epic"
	f.api.Mu.Lock()
	f.api.DropEpicType = true
	f.api.Mu.Unlock()
	b := batch(group)
	f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
	f.api.Mu.Lock()
	if !slices.Equal(f.api.Writes, []string{"issue", "type-100", "comment-7", "label-7"}) {
		t.Errorf("unconfirmed type writes = %v", f.api.Writes)
	}
	f.api.DropEpicType = false
	f.api.Mu.Unlock()
	f.removeHold()
	f.reopen(0)
	f.until(b, filed)
}

// Rejects counting only one page or only open blockers, retrying the
// existing 100th relation, and resubmitting a capacity refusal on release.
func TestFilingDependencyCapacity(t *testing.T) {
	f := setup(t, 0)
	waiting := makeDraft(t, "waiting", "Archive customer records", "Export finished accounts.")
	blocker := makeDraft(t, "blocker", "Stage recovery media", "A recovery volume is ready.")
	f.seed(40, waiting, 1, time.Time{})
	for i := range 99 {
		n := 200 + i
		f.seed(n, waiting, 2, f.now)
		f.api.Mu.Lock()
		f.api.Blockers[40] = append(f.api.Blockers[40], localIssue(n))
		f.api.Mu.Unlock()
	}
	f.api.Mu.Lock()
	f.api.PageSize = 30
	f.api.Mu.Unlock()
	blocker.Blocks = []int{40}
	f.until(batch(blocker), filed)
	f.reopen(0)
	f.until(batch(blocker), filed)
	freshBatch := func(source int, draft Draft) Batch {
		return Batch{Source: source, Home: home, Drafts: []Draft{draft}}
	}
	// Reuse the standing issue from a separate batch, which has no saved link.
	f.until(freshBatch(91, blocker), filed)

	failure := makeDraft(t, "rotate", "Rotate account secrets", "Read access moves to the replacement token.")
	failure.Blocks = []int{40}
	b := freshBatch(92, failure)
	f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
	f.api.Mu.Lock()
	if f.api.LinkAttempts != 1 || len(f.api.Blockers[40]) != 100 || !slices.Contains(f.api.Blockers[40], localIssue(100)) ||
		!strings.Contains(f.api.Comments[home][0].Body, "#40 cannot be recorded as blocked by #101. It has 100 blockers and the limit is 100.") {
		t.Errorf("attempts = %d, count = %d, comments = %v", f.api.LinkAttempts, len(f.api.Blockers[40]), f.api.Comments[home])
	}
	f.api.Mu.Unlock()
	f.removeHold()
	for range 2 {
		f.reopen(0)
		if result, after := f.file(b); result.State != Refused || after != 0 {
			t.Fatalf("refused = %+v, %v", result, after)
		}
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if f.api.LinkAttempts != 1 || len(f.api.Comments[home]) != 1 {
		t.Fatalf("repeated link or hold: %d attempts, %v", f.api.LinkAttempts, f.api.Comments[home])
	}
}

// Rejects treating every 422 as capacity or repeatedly submitting a rejected
// link. A racing success must settle by observation.
func TestFilingDependencyWriteRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		race       bool
		takeSlot   bool
		attempts   int
	}{
		{name: "concurrent success", race: true, attempts: 1},
		{name: "concurrent capacity", takeSlot: true, want: "100 blockers and the limit is 100", attempts: 1},
		{name: "unrelated refusal", want: "This dependency cannot be added", attempts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, 0)
			blocker := makeDraft(t, "blocker", "Validate archived journals", "Recovery can read the journal.")
			blocker.Blocks = []int{40}
			f.seed(40, makeDraft(t, "waiting", "Recover tenant disks", "Rebuild the parity stripes."), 1, time.Time{})
			f.api.Mu.Lock()
			f.api.RaceLink, f.api.RefuseLink = tc.race, !tc.race
			if tc.takeSlot {
				for i := range 99 {
					f.api.Blockers[40] = append(f.api.Blockers[40], localIssue(200+i))
				}
				f.api.BlockerOnRefusal = 299
			}
			f.api.Mu.Unlock()
			b := batch(blocker)
			if tc.race {
				f.until(b, filed)
				f.reopen(0)
				f.until(b, filed)
			} else {
				f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
				f.reopen(0)
				f.file(b)
				f.api.Mu.Lock()
				if f.api.LinkAttempts != 1 || !strings.Contains(f.api.Comments[home][0].Body, tc.want) {
					t.Errorf("initial refusal: attempts = %d, comments = %v", f.api.LinkAttempts, f.api.Comments[home])
				}
				f.api.Mu.Unlock()
				f.removeHold()
				for range 2 {
					f.reopen(0)
					if result, after := f.file(b); result.State != Refused || after != 0 {
						t.Fatalf("refusal = %+v, %v", result, after)
					}
				}
			}
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if f.api.LinkAttempts != tc.attempts || len(f.api.Created) != 1 ||
				slices.Contains(f.api.Blockers[40], localIssue(100)) != tc.race {
				t.Fatalf("attempts = %d, creates = %v, blockers = %v", f.api.LinkAttempts, f.api.Created, f.api.Blockers[40])
			}
		})
	}
}

// Rejects adding a 101st child when a paginated listing temporarily omits
// the 100th, dropping the pending placement on restart, or recreating a child.
func TestFilingFullEpicResumesSavedPlacement(t *testing.T) {
	f := setup(t, 0)
	first := makeDraft(t, "first", "Repair restore logs", "The journal records skipped volumes.")
	second := makeDraft(t, "second", "Allocate network routes", "Traffic can reach the new cluster.")
	f.api.Mu.Lock()
	for i := range 98 {
		f.api.Parents[200+i] = localIssue(epic)
	}
	f.api.PageSize = 30
	f.api.HiddenSubIssues = []int{100}
	f.api.Mu.Unlock()

	b := batch(first, second)
	for range 2 {
		result, after := f.file(b)
		want := PendingPlacement{DraftKey: second.Key, Parent: epic, Child: 101}
		if result.State != Filing || result.Pending == nil || *result.Pending != want ||
			!slices.Equal(result.Issues, []int{100, 101}) || after <= 0 {
			t.Fatalf("pending placement = %+v, %v", result, after)
		}
		f.reopen(0)
	}
	f.api.Mu.Lock()
	if f.api.ParentAttempts != 1 || len(f.api.Comments[home]) != 0 {
		t.Errorf("full epic attempts = %d, writes = %v", f.api.ParentAttempts, f.api.Writes)
	}
	f.api.Parents[100] = localIssue(300)
	f.api.Mu.Unlock()
	b.Drafts[1].Parent = 500 // A resumed placement uses the saved epic.
	result, _ := f.until(b, filed)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if result.Pending != nil || f.api.Parents[101] != localIssue(epic) || f.api.Parents[100] != localIssue(300) ||
		!slices.Equal(f.api.Writes, []string{"issue", "issue", "parent-100", "parent-101"}) {
		t.Fatalf("resumed = %+v, parents = %v, writes = %v", result, f.api.Parents, f.api.Writes)
	}
}

// Rejects sharing or sealing a pending placement when another caller submits
// different draft keys for the same source.
func TestFilingPendingPlacementBelongsToItsBatch(t *testing.T) {
	for _, matches := range []bool{false, true} {
		t.Run(fmt.Sprintf("open match %t", matches), func(t *testing.T) {
			f := setup(t, 0)
			first := batch(makeDraft(t, "first", "Repair restore logs", "The journal records skipped volumes."))
			other := batch(makeDraft(t, "second", "Allocate network routes", "Traffic can reach the new cluster."))
			if matches {
				f.seed(31, other.Drafts[0], 1, time.Time{})
			}
			f.api.Mu.Lock()
			for i := range issues.RelationLimit - 1 {
				f.api.Parents[200+i] = localIssue(epic)
			}
			f.api.Mu.Unlock()

			want := PendingPlacement{DraftKey: first.Drafts[0].Key, Parent: epic, Child: 100}
			if result, _ := f.file(first); result.State != Filing || result.Pending == nil || *result.Pending != want {
				t.Fatalf("first filing = %+v", result)
			}
			f.reopen(0)
			if result, after := f.file(other); result.State != Filing || result.Pending != nil || after <= 0 {
				t.Errorf("independent filing = %+v, %v", result, after)
			}
			row, err := f.store.Get(t.Context(), controlplane.Key{Kind: controlplane.Filing, ID: first.id()})
			if err != nil {
				t.Fatal(err)
			}
			var saved record
			if err := json.Unmarshal(row.Data, &saved); err != nil {
				t.Fatal(err)
			}
			if row.Phase != string(Filing) || saved.Pending == nil || *saved.Pending != want {
				t.Fatalf("shared filing phase = %s, pending = %+v", row.Phase, saved.Pending)
			}

			f.reopen(0)
			f.api.Mu.Lock()
			delete(f.api.Parents, 200)
			delete(f.api.Parents, 201)
			f.api.Mu.Unlock()
			f.until(first, filed)
			result, _ := f.until(other, filed)
			wantOther := 101
			if matches {
				wantOther = 31
			}
			if !slices.Equal(result.Issues, []int{wantOther}) {
				t.Fatalf("independent batch after release = %+v", result)
			}
		})
	}
}

// Rejects taking an HTTP status alone as evidence of a full parent and
// resubmitting a rejected placement on every pass while the parent is full.
func TestFilingParentWriteRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		race, full   bool
	}{
		{name: "concurrent placement", race: true},
		{name: "reported capacity", reason: fmt.Sprintf("An issue can have at most %d sub-issues", issues.RelationLimit), full: true},
		{name: "unrelated rejection", reason: "Issue nesting depth exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, 0)
			f.api.Mu.Lock()
			f.api.RaceParent, f.api.ParentRefusal = tc.race, tc.reason
			f.api.Parents[200] = localIssue(epic)
			if tc.full {
				for i := range issues.RelationLimit - 1 {
					f.api.Parents[200+i] = localIssue(epic)
				}
				f.api.HiddenSubIssues = []int{200 + issues.RelationLimit - 2}
			}
			f.api.Mu.Unlock()
			b := batch(makeDraft(t, "route", "Allocate network routes", "Traffic can reach the new cluster."))
			switch {
			case tc.race:
				f.until(b, filed)
			case tc.full:
				for range 2 {
					if result, _ := f.file(b); result.State != Filing || result.Pending == nil {
						t.Fatalf("full placement = %+v", result)
					}
					f.reopen(0)
				}
			default:
				f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
			}
			f.api.Mu.Lock()
			if f.api.ParentAttempts != 1 || !tc.race && f.api.Parents[100].Number != 0 {
				t.Errorf("attempts = %d, writes = %v", f.api.ParentAttempts, f.api.Writes)
			}
			if !tc.race && !tc.full && !strings.Contains(f.api.Comments[home][0].Body, tc.reason) {
				t.Errorf("unrelated refusal = %v", f.api.Comments[home])
			}
			if tc.full {
				// A split frees one place by putting two members in a new group.
				// The refreshed count is still 99, as it was before the refusal.
				delete(f.api.Parents, 200)
				delete(f.api.Parents, 201)
				f.api.Parents[500] = localIssue(epic)
				f.api.HiddenSubIssues = nil
				f.api.ParentRefusal = ""
			}
			f.api.Mu.Unlock()
			if tc.full {
				f.until(b, filed)
				f.api.Mu.Lock()
				defer f.api.Mu.Unlock()
				if f.api.ParentAttempts != 2 || f.api.Parents[100] != localIssue(epic) {
					t.Fatalf("resumed placement = %+v after %d attempts", f.api.Parents[100], f.api.ParentAttempts)
				}
			}
		})
	}
}

// Rejects waiting for a formerly visible member to disappear when the only
// members moved or removed were missing from the listing during the refusal.
func TestFilingReportedFullEpicResumesAfterHiddenChildRemoved(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprintf("group hidden children %t", group), func(t *testing.T) {
			f := setup(t, 0)
			f.api.Mu.Lock()
			// The filing's home is already a direct child.
			for i := range issues.RelationLimit - 1 {
				f.api.Parents[200+i] = localIssue(epic)
			}
			hidden := []int{200}
			if group {
				hidden = append(hidden, 201)
			}
			f.api.HiddenSubIssues = hidden
			f.api.ParentRefusal = fmt.Sprintf("An issue can have at most %d sub-issues", issues.RelationLimit)
			f.api.IssueEvents[epic] = []github.IssueEvent{{ID: 1, Event: "sub_issue_removed"}}
			f.api.Mu.Unlock()
			b := batch(makeDraft(t, "route", "Allocate network routes", "Traffic can reach the new cluster."))
			for pass := range 2 {
				if result, after := f.file(b); result.State != Filing || result.Pending == nil || after <= 0 {
					t.Fatalf("pending placement = %+v, %v", result, after)
				}
				if pass == 0 {
					// A newly omitted child is still attached and does not free room.
					f.api.Mu.Lock()
					f.api.HiddenSubIssues = append(slices.Clone(hidden), 202)
					f.api.Mu.Unlock()
				}
				f.reopen(0)
			}
			f.api.Mu.Lock()
			if f.api.ParentAttempts != 1 {
				t.Errorf("submitted %d writes while the epic was full", f.api.ParentAttempts)
			}
			for _, n := range hidden {
				if group {
					f.api.Parents[n] = localIssue(500)
				} else {
					delete(f.api.Parents, n)
				}
				f.api.IssueEvents[epic] = append(f.api.IssueEvents[epic], github.IssueEvent{ID: int64(n), Event: "sub_issue_removed"})
			}
			if group {
				f.api.Parents[500] = localIssue(epic)
			}
			f.api.HiddenSubIssues = nil
			f.api.ParentRefusal = ""
			f.api.Mu.Unlock()
			f.until(b, filed)
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if f.api.ParentAttempts != 2 || f.api.Parents[100] != localIssue(epic) {
				t.Fatalf("resumed placement = %+v after %d attempts", f.api.Parents[100], f.api.ParentAttempts)
			}
		})
	}
}

// Rejects closing a cycle with a link already added by this batch.
func TestFilingRefusesCycleAcrossDraftLinks(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "draft", "Assemble backup catalogue", "Backup archives can be listed.")
	f.seed(40, makeDraft(t, "work", "Migrate tenant data", "Existing tenants move to the replacement service."), 1, time.Time{})
	draft.Blocks, draft.BlockedBy = []int{40}, []int{40}
	b := batch(draft)
	f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(f.api.Blockers[100], []github.IssueRef{localIssue(40)}) || len(f.api.Blockers[40]) != 0 ||
		f.api.LinkAttempts != 1 || !strings.Contains(f.api.Comments[home][0].Body, "would create a dependency cycle") {
		t.Fatalf("blockers = %v, writes = %v, comments = %v", f.api.Blockers, f.api.Writes, f.api.Comments[home])
	}
}
