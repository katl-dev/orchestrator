package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control"
)

// The job type is unexported, so the snapshot is built the way main receives it.
func TestPrintStatus(t *testing.T) {
	now := time.Now()
	var st control.Status
	err := json.Unmarshal([]byte(`{"repo":"o/r","slots":3,"slots_used":1,"issues":[
		{"number":7,"title":"running one","action":"implement","reason":"no pull request","spend":1.5,"job":{
			"kind":"implement","started":"`+now.Add(-5*time.Minute).Format(time.RFC3339Nano)+`",
			"role":"implementer","profile":"c/opus/high"},
			"last":"reviewer changes: missing a test","last_at":"`+now.Add(-90*time.Second).Format(time.RFC3339Nano)+`"},
		{"number":9,"title":"blocked one","action":"wait","reason":"blocked by #7"}]}`), &st)
	if err != nil {
		t.Fatal(err)
	}

	var def bytes.Buffer
	if err := printStatus(&def, st, false, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 of 3 slots in use", "#7", "implementer (c/opus/high)", "$1.50", "reviewer changes: missing a test (2m0s ago)", "https://github.com/o/r/issues/7"} {
		if !strings.Contains(def.String(), want) {
			t.Errorf("default output lacks %q:\n%s", want, def.String())
		}
	}
	if strings.Contains(def.String(), "#9") {
		t.Errorf("default output lists an issue with no job:\n%s", def.String())
	}

	var full bytes.Buffer
	if err := printStatus(&full, st, true, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full.String(), "blocked by #7") {
		t.Errorf("verbose output lacks the idle issue:\n%s", full.String())
	}
}

func TestPrintStatusStartsWithBuildWarning(t *testing.T) {
	const build = "build carries no identity; the rebuild rule is off"
	const behind = "default branch holds changes this build lacks\n    rebuild kindling"
	for _, st := range []control.Status{
		{Repo: "o/r", Slots: 3, Build: build},
		{Repo: "o/r", Slots: 3, Behind: behind},
	} {
		var out bytes.Buffer
		if err := printStatus(&out, st, false, time.Now()); err != nil {
			t.Fatal(err)
		}
		if want := st.Build + st.Behind + "\no/r: 0 of 3 slots in use\n"; !strings.HasPrefix(out.String(), want) {
			t.Errorf("status = %q, want it to start with %q", out.String(), want)
		}
	}
}

// Work that waits on CI or review has no job but is still in progress, and an
// issue that never started is not.
func TestPrintStatusListsStartedWork(t *testing.T) {
	var st control.Status
	err := json.Unmarshal([]byte(`{"repo":"o/r","slots":3,"issues":[
		{"number":7,"title":"waiting on CI","action":"wait","reason":"CI running on abc","started":true,"pr":31,"spend":2},
		{"number":9,"title":"not started","action":"implement","reason":"no pull request"}]}`), &st)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := printStatus(&out, st, false, time.Now()); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"nothing running", "#7", "#31", "CI running on abc"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "#9") {
		t.Errorf("output lists an issue that has not started:\n%s", out.String())
	}
}

// Reject hiding the report without -v or printing only cycle membership.
func TestPrintStatusReportsStalls(t *testing.T) {
	st := control.Status{
		Stalled: true,
		DeadEnds: []control.DeadEndState{{
			Number: 13, Title: "A dependency", Reason: "carries `kindling/skip`",
			Holds: []int{25, 30}, Action: "remove `kindling/skip` from #13",
		}},
		Cycles: []control.CycleState{{
			Members: []int{3, 5, 7}, Text: "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3",
		}},
	}

	var out bytes.Buffer
	if err := printStatus(&out, st, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Stalled: no selected issue is ready and no job is running.",
		"Dead ends:\n#13 A dependency: carries `kindling/skip`; holds up #25, #30; to clear it: remove `kindling/skip` from #13",
		"Cycles:\n#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// Status is not printed from a half-built view: it waits for the sync, says so
// once, and returns the first status that is synced.
func TestAwaitSyncedWaitsAndSaysSo(t *testing.T) {
	calls := 0
	fetch := func() (control.Status, error) {
		calls++
		return control.Status{Repo: "o/r", Synced: calls == 3}, nil
	}

	var out bytes.Buffer
	st, err := awaitSynced(fetch, &out, time.Millisecond)

	if err != nil || !st.Synced || calls != 3 {
		t.Fatalf("got synced=%v after %d fetches, err %v", st.Synced, calls, err)
	}
	if got := strings.Count(out.String(), "syncing..."); got != 1 {
		t.Errorf("said syncing %d times:\n%s", got, out.String())
	}

	out.Reset()
	if _, err := awaitSynced(func() (control.Status, error) { return control.Status{Synced: true}, nil }, &out, time.Millisecond); err != nil || out.Len() != 0 {
		t.Errorf("a synced kindling printed %q, err %v", out.String(), err)
	}
}

// Both status modes end with the same measures, expressed per merged PR.
func TestPrintMergedMeasures(t *testing.T) {
	st := control.Status{Measures: control.Measures{
		Merged: 2, Cost: 7, ReachedCheck: 3, PassedFirst: 2, Rounds: 7, FreshStarts: 3,
	}}
	const want = "merged since start: 2 PRs; $3.50 per PR; first check passed in 2 of 3 implementer attempts that reached one; 3.50 rounds per PR; 1.50 fresh starts per PR\n"
	for _, verbose := range []bool{false, true} {
		var out bytes.Buffer
		if err := printStatus(&out, st, verbose, time.Now()); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(out.String(), want) || verbose && !strings.Contains(out.String(), "total") {
			t.Errorf("verbose=%t, output = %q", verbose, out.String())
		}
	}
}

func TestPrintStatusSpreadEvidence(t *testing.T) {
	var st control.Status
	err := json.Unmarshal([]byte(`{"repo":"o/r","spread":{
		"End":"window-end","Changes":4,"Review":"no findings","Reviews":2,"ReviewSpend":1.5,"InexactReviews":1,
		"Files":{"total":[2,4]},"Coverage":{"Dollars":{"Total":4}},
		"Deferred":1,"Omissions":{"Paths":2},
		"Measurements":[
			{"Signal":{"Key":{"Measure":"separate_groups","Path":"unit","Unit":true},"Count":2,"Threshold":2},"GroupSupport":[2,3,0],"Support":5},
			{"Signal":{"Key":{"Measure":"gain_set","Members":"a.go\u0000\u0000b.go\u0000\u0000c.go\u0000"},"Count":2,"Denominator":4,"Threshold":2,"MemberGains":[2,3,2]},"Support":2}
		],
		"Decisions":[{"Key":{"Measure":"hot","Path":"a.go"},
			"Judged":{"Count":42,"Denominator":300},"Next":{"Count":1,"Denominator":3},"Reason":"necessary work"}],
		"Corrections":[
			{"Issue":19,"State":"filling","Have":3,"Want":4,"First":"merge","Last":"merge","DesignPR":31,"Tasks":[32,33],"PullRequests":[34,35]},
			{"Issue":20,"State":"waiting for default-branch history"},
			{"Issue":21,"State":"closed without correction","Detail":"no matching merge on the default branch"},
			{"Issue":22,"State":"missing evidence","Detail":"insufficient first-parent history before correction"},
			{"Issue":24,"State":"compared","Finding":{"Key":{"Measure":"hot","Path":"a.go"}},
			 "Result":{"Before":{"End":"before","Measure":{"Key":{"Measure":"hot","Path":"a.go"},"Count":3,"Denominator":4,"Threshold":50},"Support":3},
			 "Movement":[{"Commit":"split-merge","Splits":[{"Source":"a.go","Destinations":["left/a.go","right/b.go"]}]}],
			 "After":{"End":"after","Notes":["original measure incomparable"],"Names":[
				{"Original":{"Path":"missing.go"},"AtEnd":{"Name":{"Path":"missing.go","State":"retired"}}},
				{"Original":{"Path":"a.go"},"AtEnd":{"Name":{"Path":"a.go","State":"retired"}},"Support":{"Changes":2},"Parts":[
					{"Name":{"Path":"left/a.go"},"Changes":1},{"Name":{"Path":"right/b.go"},"Changes":2}
				]}
			 ]}}}
		]
	}}`), &st)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printStatus(&out, st, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Spread window window-end (4 changes), no findings", "median 2, p90 4",
		"median spend unknown (0/4 known)", "window reviews: 2", "$1.50 recorded", "2 paths",
		"left at 14%, revisit at 33.33%",
		"groups 2 and 3 changes, 0 overlapping", "\"b.go\" gained in 3 eligible changes",
		"design documentation merged in PR #31", "implementation issues [32 33], merged PRs [34 35]",
		"after window filling: 3/4 changes", "waiting for default-branch history",
		"closed without correction", "missing evidence", "insufficient first-parent history before correction",
		"https://github.com/o/r/issues/21", "original measure hot \"a.go\" = 3/4 (floor 50%)",
		"original measure incomparable", "original path missing or split", "affected cohort: empty cohort",
		"structural work: 0 moves, 1 splits", "split cohort union: 2 changes", "part \"left/a.go\": 1 changes",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "path support: empty cohort") || strings.Contains(out.String(), "split-merge split") {
		t.Fatalf("missing path displayed as an empty observation or movement details shown without verbosity:\n%s", out.String())
	}
	out.Reset()
	if err := printStatus(&out, st, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "split-merge split \"a.go\"") {
		t.Fatalf("verbose status lacks split detail:\n%s", out.String())
	}
}
