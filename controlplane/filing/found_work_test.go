package filing

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/release"
)

const namedScope = `
[scope]
milestone = "next-release"
`

const foundReleaseConfig = `
[release]
scheme = "calendar"
branch = "release/{version}"
environment = "release"
admit_priority = %d
found_admitted = 1
found_filed = %d
[release.cut]
workflow = ".github/workflows/cut.yml"
ref = "main"
inputs = { version = "{version}" }
[release.publish]
workflow = ".github/workflows/release.yml"
retry_input = "retry"
decide_job = "Decide"
`

func (f *fixture) openRelease(key string, milestone int, phase release.Phase) {
	f.t.Helper()
	data, err := json.Marshal(release.Record{Key: key, Milestone: milestone})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.Write(f.t.Context(), controlplane.Key{Kind: controlplane.Release, ID: key}, controlplane.Change{
		Phase: string(phase),
		Data:  data,
		Cause: "release opened",
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) requireFoundWork(key string, filed, joined int, excess ...controlplane.OverLimitDraft) {
	f.t.Helper()
	work, err := f.store.FoundWork(f.t.Context(), key)
	if err != nil || work.Filed != filed || work.Joined != joined || !slices.Equal(work.OverLimit, excess) {
		f.t.Fatalf("FoundWork(%q) = %+v, %v, want filed %d, joined %d, over limit %+v", key, work, err, filed, joined, excess)
	}
}

func (f *fixture) requireMilestones(want ...int) {
	f.t.Helper()
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	var got []int
	for _, issue := range f.api.Created {
		got = append(got, issue.Milestone)
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("milestones on issue creates = %v, want %v", got, want)
	}
}

// Rejects isolating limits by source, counting only earlier batches, moving
// a match, or retrying an over-limit draft when a new release has room.
func TestFoundWorkReleaseAllotments(t *testing.T) {
	f := setup(t, 0)
	f.targetExtra = namedScope + fmt.Sprintf(foundReleaseConfig, 1, 3)
	f.loadFields()
	f.openRelease("first", 8, release.Opening)
	top := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	top.Priority = "p0"
	low := makeDraft(t, "threads", "Worker thread count", "CPU affinity pins each worker to its core.")
	low.Priority = "p1"
	first := Batch{Source: source, Home: home, Found: true, Drafts: []Draft{low, top}}
	got, _ := f.file(first)
	if got.State != Filed || !slices.Equal(got.Issues, []int{100, 101}) || !slices.Equal(got.OverLimit, []bool{false, false}) {
		t.Fatalf("first batch = %+v", got)
	}

	next := makeDraft(t, "archive", "Archive journal files", "Compression shrinks rotated journals.")
	overflow := makeDraft(t, "volume", "Reclaim storage volume", "Discard unused sectors once parity is computed.")
	next.Priority, overflow.Priority = "p0", "p0"
	second := Batch{Source: source + 1, Home: home, Found: true, Drafts: []Draft{next, overflow}}
	wantOver := controlplane.OverLimitDraft{Source: second.Source, Key: overflow.Key, Title: overflow.Title.Markdown()}
	requireSecond := func() {
		t.Helper()
		got, after := f.file(second)
		if got.State != Filed || after != 0 || !slices.Equal(got.Issues, []int{102, 0}) || !slices.Equal(got.OverLimit, []bool{false, true}) {
			t.Fatalf("second batch = %+v, %s", got, after)
		}
	}
	requireSecond()
	f.requireMilestones(0, 8, 0)
	f.requireFoundWork("first", 3, 1, wantOver)
	pending, err := f.store.FilingKeys(t.Context(), home)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending filings = %v, %v", pending, err)
	}

	match := makeDraft(t, "calendar", "Calendar leap day", "February accepts a twenty-ninth day in leap years.")
	match.Priority = "p0"
	f.seed(21, match, 1, time.Time{})
	f.api.Mu.Lock()
	existing := &f.api.Issues[len(f.api.Issues)-1]
	existing.Labels, existing.Milestone = []string{"custom"}, 13
	f.api.FieldValues[21] = map[string]string{"Priority": "p1"}
	f.api.Mu.Unlock()
	got, _ = f.file(Batch{Source: source + 2, Home: home, Found: true, Drafts: []Draft{match}})
	if got.State != Filed || !slices.Equal(got.Issues, []int{21}) || !slices.Equal(got.OverLimit, []bool{false}) {
		t.Fatalf("matched batch at limit = %+v", got)
	}
	f.api.Mu.Lock()
	if existing.Milestone != 13 || !slices.Equal(existing.Labels, []string{"custom"}) || f.api.FieldValues[21]["Priority"] != "p1" {
		t.Errorf("matched issue changed: %+v, fields %v", existing, f.api.FieldValues[21])
	}
	f.api.Mu.Unlock()

	other := makeDraft(t, "screen", "Monitor brightness", "Adjust display luminance automatically.")
	other.Priority = "p0"
	got, _ = f.file(Batch{Source: source + 3, Home: home, Drafts: []Draft{other}})
	if got.State != Filed || !slices.Equal(got.Issues, []int{103}) || !slices.Equal(got.OverLimit, []bool{false}) {
		t.Fatalf("unflagged batch at limit = %+v", got)
	}
	f.requireMilestones(0, 8, 0, 0)
	f.requireFoundWork("first", 3, 1, wantOver)

	f.api.Mu.Lock()
	writes := slices.Clone(f.api.Writes)
	f.api.Mu.Unlock()
	f.reopen(0)
	f.file(first)
	requireSecond()
	f.requireFoundWork("first", 3, 1, wantOver)
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := db.ExecContext(t.Context(), "DELETE FROM releases WHERE id = ?", "first"); err != nil {
		t.Fatal(err)
	}
	f.openRelease("second", 14, release.Planning)
	requireSecond()
	f.api.Mu.Lock()
	if !slices.Equal(f.api.Writes, writes) {
		t.Errorf("replaying an over-limit draft sent writes: %v, previously %v", f.api.Writes, writes)
	}
	f.api.Mu.Unlock()
	f.requireFoundWork("first", 3, 1, wantOver)
	f.requireFoundWork("second", 0, 0)
	got, _ = f.file(Batch{Source: source + 4, Home: home, Found: true, Drafts: []Draft{overflow}})
	if got.State != Filed || !slices.Equal(got.Issues, []int{104}) || !slices.Equal(got.OverLimit, []bool{false}) {
		t.Fatalf("new draft in next release = %+v", got)
	}
	f.requireMilestones(0, 8, 0, 0, 14)
	f.requireFoundWork("second", 1, 1)
}

// Rejects reallotting a slot or losing the milestone when recovering a POST.
func TestFoundWorkRecoversCreate(t *testing.T) {
	f := setup(t, 0)
	f.targetExtra = namedScope + fmt.Sprintf(foundReleaseConfig, 1, 1)
	f.loadFields()
	f.openRelease("first", 8, release.Working)
	draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	draft.Priority = "p0"
	b := Batch{Source: source, Home: home, Found: true, Drafts: []Draft{draft}}
	f.api.Mu.Lock()
	f.api.IssueOutcomes = []string{"closed"}
	f.api.Mu.Unlock()
	got, _ := f.file(b)
	if got.State != Filing {
		t.Fatalf("lost response settled early: %+v", got)
	}
	f.requireFoundWork("first", 1, 1)
	f.reopen(0)
	got, _ = f.until(b, filed)
	if !slices.Equal(got.Issues, []int{100}) || !slices.Equal(got.OverLimit, []bool{false}) {
		t.Fatalf("recovered filing = %+v", got)
	}
	f.file(b)
	f.requireMilestones(8)
	f.requireFoundWork("first", 1, 1)
}

// Rejects reserving slots without serializing the count and saved decision.
func TestFoundWorkConcurrentSources(t *testing.T) {
	f := setup(t, 0)
	const limit = 2
	f.targetExtra = namedScope + fmt.Sprintf(foundReleaseConfig, 1, limit)
	f.reopen(0)
	f.openRelease("first", 8, release.Planning)
	topics := []string{
		"astronomy",
		"birch",
		"coal",
		"desert",
		"ember",
		"fresco",
		"granite",
		"harbor",
		"ink",
		"jasmine",
		"kelp",
		"linen",
		"marble",
		"nectar",
		"ochre",
		"prairie",
	}
	var group sync.WaitGroup
	start := make(chan struct{})
	for i, topic := range topics {
		draft := makeDraft(t, topic, topic, topic)
		group.Go(func() {
			<-start
			b := Batch{Source: source + i, Home: home, Found: true, Drafts: []Draft{draft}}
			got, after, err := f.filer.File(t.Context(), b)
			if err != nil || got.State != Filed || after != 0 {
				t.Errorf("file %s = %+v, %s, %v", topic, got, after, err)
			}
		})
	}
	close(start)
	group.Wait()
	f.requireMilestones(0, 0)
	work, err := f.store.FoundWork(t.Context(), "first")
	if err != nil || work.Filed != limit || work.Joined != 0 || len(work.OverLimit) != len(topics)-limit {
		t.Fatalf("concurrent allotments = %+v, %v", work, err)
	}
	for i := 1; i < len(work.OverLimit); i++ {
		if work.OverLimit[i-1].Source >= work.OverLimit[i].Source {
			t.Fatalf("excess drafts out of source order: %+v", work.OverLimit)
		}
	}
}

// Rejects admitting a draft without priority when the bar is past the list.
func TestFoundWorkAdmitPositionPastPriorityOptions(t *testing.T) {
	f := setup(t, 0)
	f.targetExtra = namedScope + fmt.Sprintf(foundReleaseConfig, 3, 2)
	f.loadFields()
	f.openRelease("first", 8, release.Planning)
	without := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	with := makeDraft(t, "archive", "Archive journal files", "Compression shrinks rotated journals.")
	with.Priority = "p1"
	got, _ := f.file(Batch{Source: source, Home: home, Found: true, Drafts: []Draft{without, with}})
	if got.State != Filed || !slices.Equal(got.Issues, []int{100, 101}) {
		t.Fatalf("filing = %+v", got)
	}
	f.requireMilestones(0, 8)
	f.requireFoundWork("first", 2, 1)
}

// Rejects applying limits or assigning a milestone without a release in work.
func TestFoundWorkOutsideRelease(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale release %t", stale), func(t *testing.T) {
			f := setup(t, 0)
			f.targetExtra = namedScope
			if stale {
				f.openRelease("first", 8, release.Planning)
			} else {
				f.targetExtra += fmt.Sprintf(foundReleaseConfig, 1, 1)
			}
			f.loadFields()
			first := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			second := makeDraft(t, "archive", "Archive journal files", "Compression shrinks rotated journals.")
			first.Priority, second.Priority = "p0", "p0"
			f.api.Mu.Lock()
			f.api.Milestones = []githubtest.TestMilestone{{Number: 8, Title: "next-release"}}
			f.api.Mu.Unlock()
			f.seed(home, first, 1, time.Time{})
			f.api.Mu.Lock()
			f.api.Issues[0].Milestone = 8
			f.api.Mu.Unlock()
			got, _ := f.file(Batch{Source: home, Home: home, Found: true, Drafts: []Draft{first, second}})
			if got.State != Filed || !slices.Equal(got.Issues, []int{100, 101}) || !slices.Equal(got.OverLimit, []bool{false, false}) {
				t.Fatalf("filing outside release = %+v", got)
			}
			f.requireMilestones(0, 0)
			f.requireFoundWork("first", 0, 0)
		})
	}
}
