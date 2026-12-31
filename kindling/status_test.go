package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
)

// Reject reordering the path, printing full titles, or printing a table for a
// cycle.
func TestPrintCriticalPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		path status.CriticalPath
		want string
	}{
		{
			name: "path",
			path: status.CriticalPath{Path: []status.IssueState{
				{Number: 25, Title: "1234567890123456789012345678901234567890extra", Action: "none", Reason: "not worked"},
				{Number: 12, Title: "Target", Action: "wait", Reason: "blocked by #25"},
			}},
			want: "ISSUE  TITLE                                     ACTION  REASON\n" +
				"#25    123456789012345678901234567890123456789…  none    not worked\n" +
				"#12    Target                                    wait    blocked by #25\n",
		},
		{
			name: "cycle",
			path: status.CriticalPath{Cycles: []backlog.Cycle{
				{Text: "#3 waits for #5; #5 waits for #3"},
				{Text: "#7 waits for #7"},
			}},
			want: "#12 has no critical path because of a dependency cycle\n" +
				"#3 waits for #5; #5 waits for #3\n#7 waits for #7\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := printCriticalPath(&out, 12, tc.path); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); got != tc.want {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

// Reject mixing slotless jobs into the slot table, omitting free slots or the
// window review, or substituting role and profile for the API's activity.
func TestPrintStatus(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	var st status.Status
	err := json.Unmarshal([]byte(`{"repo":"o/r","slots":4,"slots_used":3,"slot_rows":[
		{"state":"held","job":{"number":7,"kind":"implement","activity":"implementer (one/a/low)",
			"started":"2026-12-27T09:55:00Z","spend":1.5,"last":"reviewer changes: missing a test","last_at":"2026-12-27T09:58:30Z"}},
		{"state":"held","job":{"number":9,"kind":"implement","activity":"running checks","started":"2026-12-27T09:56:00Z"}},
		{"state":"held","job":{"number":0,"kind":"window-review","activity":"architecture (two/c/low)","started":"2026-12-27T09:57:00Z"}},
		{"state":"free"}],"slotless_jobs":[
		{"number":12,"kind":"rebase","activity":"waiting for a slot","started":"2026-12-27T09:58:00Z"}],"issues":[
		{"number":13,"title":"blocked one","action":"wait","reason":"blocked by #7"}]}`), &st)
	if err != nil {
		t.Fatal(err)
	}
	st.Draining = true

	var def bytes.Buffer
	if err := printStatus(&def, st, false, now); err != nil {
		t.Fatal(err)
	}
	tables, _, _ := strings.Cut(def.String(), "\nArchitectural review:")
	const want = `o/r: 3 of 4 slots in use
draining: running agent turns finish, everything else is cancelled

STATE ISSUE JOB ACTIVITY RUNNING SPEND LAST RESULT LINK
held #7 implement implementer (one/a/low) 5m0s $1.50 reviewer changes: missing a test (2m0s ago) https://github.com/o/r/issues/7
held #9 implement running checks 4m0s $0.00 - https://github.com/o/r/issues/9
held window review window-review architecture (two/c/low) 3m0s - - -
free - - - - - - -

jobs without a slot
ISSUE JOB ACTIVITY RUNNING SPEND LAST RESULT LINK
#12 rebase waiting for a slot 2m0s $0.00 - https://github.com/o/r/issues/12
`
	if got := withoutColumnPadding(tables); got != want {
		t.Errorf("default tables:\n%s\nwant:\n%s", got, want)
	}

	var full bytes.Buffer
	if err := printStatus(&full, st, true, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full.String(), "blocked by #7") {
		t.Errorf("verbose output lacks the idle issue:\n%s", full.String())
	}
}

func withoutColumnPadding(table string) string {
	lines := strings.Split(table, "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return strings.Join(lines, "\n")
}

// Reject dropping legacy jobs, inferring their slots from the aggregate count,
// sorting job numbers as text, or using the same order for jobs and issues.
func TestPrintStatusFromOlderService(t *testing.T) {
	const legacy = `{"repo":"o/r","synced":true,"slots":3,"slots_used":1,"issues":[
		{"number":42,"job":{"kind":"rebase","started":"2026-12-27T09:57:00Z"}},
		{"number":7,"spend":1.5,"last":"planner done","last_at":"2026-12-27T09:54:00Z",
			"job":{"kind":"implement","role":"implementer","profile":"one/a/low","started":"2026-12-27T09:55:00Z"}},
		{"number":12,"action":"wait","reason":"CI running","started":true,"pr":14}]}`
	st, err := status.Decode(strings.NewReader(legacy))
	if err != nil {
		t.Fatal(err)
	}
	numbers := make([]int, len(st.Issues))
	for i, issue := range st.Issues {
		numbers[i] = issue.Number
	}
	if want := []int{42, 7, 12}; !slices.Equal(numbers, want) {
		t.Errorf("decoded issue order = %v, want %v", numbers, want)
	}
	var out bytes.Buffer
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	if err := printStatus(&out, st, false, now); err != nil {
		t.Fatal(err)
	}
	tables, _, _ := strings.Cut(out.String(), "\nArchitectural review:")
	const want = `o/r: 1 of 3 slots in use

Slot details are unavailable from this Kindling service.

running issue jobs
ISSUE JOB ACTIVITY RUNNING SPEND LAST RESULT LINK
#7 implement implementer (one/a/low) 5m0s $1.50 planner done (6m0s ago) https://github.com/o/r/issues/7
#42 rebase activity unavailable 3m0s $0.00 - https://github.com/o/r/issues/42

in progress (a pull request or recorded attempts):
ISSUE PR ACTION SPEND REASON
#12 #14 wait $0.00 CI running
`
	if got := withoutColumnPadding(tables); got != want {
		t.Errorf("status from older service:\n%s\nwant:\n%s", got, want)
	}
}

func TestPrintStatusStartsWithBuildWarning(t *testing.T) {
	const build = "build carries no identity; the rebuild rule is off"
	const behind = "default branch holds changes this build lacks\n    rebuild kindling"
	for _, st := range []status.Status{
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

// Reject grouping by reason text, counting duplicate or unstarted waits, and
// hiding the only mention of an unshared blocker.
func TestPrintStatusSummarizesSharedBlockers(t *testing.T) {
	const input = `{"repo":"o/r","slot_rows":[],"issues":[
		{"number":19,"action":"wait","reason":"blocked by #61","started":true,"blocked_by":[61,61]},
		{"number":8,"action":"wait","reason":"blocked by #42, #50","started":true,"blocked_by":[42,50]},
		{"number":3,"action":"wait","reason":"CI running on abc","started":true},
		{"number":6,"action":"wait","reason":"blocked by #42 (Title), not worked: held","started":true,"pr":31,"spend":2,"blocked_by":[42]},
		{"number":12,"action":"implement","reason":"resume work","started":true},
		{"number":4,"action":"wait","reason":"blocked by #42","blocked_by":[42]},
		{"number":5,"action":"wait","reason":"blocked by #42","started":true,"blocked_by":[42,42]}]}`
	st, err := status.Decode(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printStatus(&out, st, false, time.Time{}); err != nil {
		t.Fatal(err)
	}
	const want = `o/r: 0 of 0 slots in use

STATE  ISSUE  JOB  ACTIVITY  RUNNING  SPEND  LAST RESULT  LINK

in progress (a pull request or recorded attempts):
  ISSUE  PR  ACTION     SPEND  REASON
  #12    -   implement  $0.00  resume work
  #3     -   wait       $0.00  CI running on abc
  #8     -   wait       $0.00  blocked by #42, #50
  #19    -   wait       $0.00  blocked by #61

started issues waiting on a shared blocker:
  #42 holds up 3: #5, #6 (PR #31), #8

Architectural review: no scout reports yet
merged since start: none
`
	if got := out.String(); got != want {
		t.Errorf("status:\n%s\nwant:\n%s", got, want)
	}

	out.Reset()
	if err := printStatus(&out, st, true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withoutColumnPadding(out.String()), "#6 wait $2.00 blocked by #42 (Title), not worked: held\n") {
		t.Errorf("verbose status lacks the summarized issue's spend and reason:\n%s", &out)
	}
}

// Reject assigning an issue to just one shared blocker or printing an empty
// table after every row has been summarized.
func TestPrintStatusOmitsTableWhenAllStartedIssuesAreSummarized(t *testing.T) {
	const input = `{"repo":"o/r","slot_rows":[],"issues":[
		{"number":8,"action":"wait","reason":"blocked by #50, #42","started":true,"blocked_by":[50,42]},
		{"number":5,"action":"wait","reason":"blocked by #42, #50","started":true,"blocked_by":[42,50]}]}`
	st, err := status.Decode(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printStatus(&out, st, false, time.Time{}); err != nil {
		t.Fatal(err)
	}
	const want = `o/r: 0 of 0 slots in use

STATE  ISSUE  JOB  ACTIVITY  RUNNING  SPEND  LAST RESULT  LINK

started issues waiting on a shared blocker:
  #42 holds up 2: #5, #8
  #50 holds up 2: #5, #8

Architectural review: no scout reports yet
merged since start: none
`
	if got := out.String(); got != want {
		t.Errorf("status:\n%s\nwant:\n%s", got, want)
	}
}

// Reject omitting work waiting on CI, including unstarted work, or sorting by
// issue number alone. Wait rows go last, including after an unblock action.
func TestPrintStatusListsStartedWork(t *testing.T) {
	var st status.Status
	err := json.Unmarshal([]byte(`{"repo":"o/r","slots":1,"slot_rows":[{"state":"free"}],"slotless_jobs":[],"issues":[
		{"number":1,"action":"wait","reason":"CI running on abc","started":true,"pr":31,"spend":2},
		{"number":2,"action":"unblock","reason":"apply decision","started":true},
		{"number":3,"action":"implement","reason":"no pull request"},
		{"number":8,"action":"wait","reason":"pending review","started":true},
		{"number":9,"action":"implement","reason":"fix the head","started":true},
		{"number":7,"action":"implement","reason":"resume work","started":true}]}`), &st)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := printStatus(&out, st, false, time.Now()); err != nil {
		t.Fatal(err)
	}

	tables, _, _ := strings.Cut(out.String(), "\nArchitectural review:")
	const want = `o/r: 0 of 1 slots in use

STATE ISSUE JOB ACTIVITY RUNNING SPEND LAST RESULT LINK
free - - - - - - -

in progress (a pull request or recorded attempts):
ISSUE PR ACTION SPEND REASON
#7 - implement $0.00 resume work
#9 - implement $0.00 fix the head
#2 - unblock $0.00 apply decision
#1 #31 wait $2.00 CI running on abc
#8 - wait $0.00 pending review
`
	if got := withoutColumnPadding(tables); got != want {
		t.Errorf("default tables:\n%s\nwant:\n%s", got, want)
	}
}

// Reject hiding the report without -v, printing only cycle membership, or
// claiming no job is running or hiding the stall during a window review.
func TestPrintStatusReportsStalls(t *testing.T) {
	stalled := status.Status{
		Repo:    "o/r",
		Slots:   1,
		Stalled: true,
		DeadEnds: []backlog.DeadEnd{{
			Number: 13,
			Title:  "A dependency",
			Reason: "carries `kindling/skip`",
			Holds:  []int{25, 30},
			Action: "remove `kindling/skip` from #13",
		}},
		Cycles: []backlog.Cycle{{
			Members: []int{3, 5, 7},
			Text:    "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3",
		}},
	}

	review := status.JobState{Number: 0, Kind: "window-review", Activity: "running review"}
	for _, tc := range []struct {
		name      string
		slotsUsed int
		slot      status.SlotState
		slotless  []status.JobState
		wantRow   string
	}{
		{
			name:      "held slot",
			slotsUsed: 1,
			slot:      status.SlotState{State: "held", Job: &review},
			wantRow:   "held window review window-review running review - - - -",
		},
		{
			name:     "without a slot",
			slot:     status.SlotState{State: "free"},
			slotless: []status.JobState{review},
			wantRow:  "window review window-review running review - - - -",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := stalled
			st.SlotsUsed = tc.slotsUsed
			st.SlotRows = []status.SlotState{tc.slot}
			st.SlotlessJobs = tc.slotless

			var out bytes.Buffer
			if err := printStatus(&out, st, false, time.Now()); err != nil {
				t.Fatal(err)
			}
			got := out.String()
			if !strings.Contains(withoutColumnPadding(got), "\n"+tc.wantRow+"\n") {
				t.Errorf("output lacks window review row %q:\n%s", tc.wantRow, got)
			}
			for _, want := range []string{
				"\n\nIssue work is stalled: no selected issue is ready and no issue job is running.\n",
				"Dead ends:\n#13 A dependency: carries `kindling/skip`; holds up #25, #30; to clear it: remove `kindling/skip` from #13",
				"Cycles:\n#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("output lacks %q:\n%s", want, got)
				}
			}
			if strings.Contains(got, "no job is running") {
				t.Errorf("output claims no job is running during a window review:\n%s", got)
			}
		})
	}
}

// Status is not printed from a half-built view: it waits for the sync, says so
// once, and returns the first status that is synced.
func TestAwaitSyncedWaitsAndSaysSo(t *testing.T) {
	calls := 0
	fetch := func() (status.Status, error) {
		calls++
		return status.Status{Repo: "o/r", Synced: calls == 3}, nil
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
	if _, err := awaitSynced(func() (status.Status, error) { return status.Status{Synced: true}, nil }, &out, time.Millisecond); err != nil || out.Len() != 0 {
		t.Errorf("a synced kindling printed %q, err %v", out.String(), err)
	}
}

// Both status modes end with the same measures, expressed per merged PR.
func TestPrintMergedMeasures(t *testing.T) {
	st := status.Status{Measures: status.Measures{
		Merged:       2,
		Cost:         7,
		ReachedCheck: 3,
		PassedFirst:  2,
		Rounds:       7,
		FreshStarts:  3,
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
	var st status.Status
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
		"Spread window window-end (4 changes), no findings",
		"median 2, p90 4",
		"median spend unknown (0/4 known)",
		"window reviews: 2",
		"$1.50 recorded",
		"2 paths",
		"left at 14%, revisit at 33.33%",
		"groups 2 and 3 changes, 0 overlapping",
		"\"b.go\" gained in 3 eligible changes",
		"design documentation merged in PR #31",
		"implementation issues [32 33], merged PRs [34 35]",
		"after window filling: 3/4 changes",
		"waiting for default-branch history",
		"closed without correction",
		"missing evidence",
		"insufficient first-parent history before correction",
		"https://github.com/o/r/issues/21",
		"original measure hot \"a.go\" = 3/4 (floor 50%)",
		"original measure incomparable",
		"original path missing or split",
		"affected cohort: empty cohort",
		"structural work: 0 moves, 1 splits",
		"split cohort union: 2 changes",
		"part \"left/a.go\": 1 changes",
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

// A drain can interrupt the first sync. Status still needs to tell the
// operator what the service is waiting for.
func TestAwaitSyncedReportsDrainBeforeFirstSync(t *testing.T) {
	var out bytes.Buffer
	calls := 0
	fetch := func() (status.Status, error) {
		calls++
		return status.Status{Draining: true, Synced: calls > 1}, nil
	}
	st, err := awaitSynced(fetch, &out, time.Millisecond)
	if err != nil || !st.Draining || st.Synced || calls != 1 || out.Len() != 0 {
		t.Fatalf("draining status = %+v after %d reads, output %q, error %v", st, calls, &out, err)
	}
}
