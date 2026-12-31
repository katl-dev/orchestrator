package workitem

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/issues"
)

func configurePriorityDisplay(f *fixture, config string) {
	f.t.Helper()
	config = strings.Replace(config, `options = ["p0"]`, `options = ["p0", "p1"]
pull_request_labels = ["priority/p0", "priority/p1"]`, 1)
	if err := f.store.RecordTarget([]byte(config), defaultHead); err != nil {
		f.t.Fatal(err)
	}
	f.repo.fieldValues = map[string]string{"Priority": "p1"}
	f.repo.issueFields = []issues.SingleSelectField{{Name: "Priority", Options: []string{"p0", "p1"}}}
}

// Reject using the effective priority or treating a hand-edited label as
// an input to scheduling. Repair only the pull request's display labels.
func TestWorkItemReconcilesPriorityLabels(t *testing.T) {
	f := setup(t)
	configurePriorityDisplay(f, fixtureTarget)
	f.openCIHead()
	pr := &f.repo.prs[0]
	pr.Labels = []string{"maintainer", "Priority/P0"}
	f.repo.openIssues = []github.Issue{
		{
			Number:      issueNumber + 1,
			State:       "OPEN",
			FieldValues: map[string]string{"Priority": "p0"},
			BlockedBy:   []github.IssueRef{{Number: issueNumber, Repository: "o/r"}},
		},
		{Number: issueNumber + 2, State: "OPEN", FieldValues: map[string]string{"Priority": "p1"}},
	}

	order := func() []controlplane.Ranked {
		cfg, _, _ := f.store.Target()
		input := controlplane.OrderInput{TopPriority: cfg.Priority.TopRank(), BlockedBy: make(map[int][]int)}
		for _, issue := range f.repo.OpenIssues() {
			entry, blockers, _ := selection.OrderEntry(cfg, "o/r", issue)
			entry.Ready = len(blockers) == 0
			input.Open = append(input.Open, entry)
			input.BlockedBy[entry.Number] = blockers
		}
		return controlplane.WorkOrder(input)
	}
	before := order()
	if len(before) != 2 || before[0].Number != issueNumber || !before[0].Top {
		t.Fatalf("work order = %v, want blocker first at inherited top priority", before)
	}
	pass := func(labels, writes []string) {
		t.Helper()
		f.repo.writes = nil
		f.pass()
		if !slices.Equal(pr.Labels, labels) || !slices.Equal(f.repo.writes, writes) {
			t.Fatalf("labels = %v, want %v, writes = %v, want %v", pr.Labels, labels, f.repo.writes, writes)
		}
	}
	second := []string{"maintainer", "priority/p1"}
	pass(second, []string{"label:priority/p1", "unlabel:Priority/P0"})
	pass(second, nil)

	pr.Labels = []string{"maintainer", "priority/p0"}
	pass(second, []string{"label:priority/p1", "unlabel:priority/p0"})
	snapshot, err := f.repo.Issue(t.Context(), issueNumber)
	if err != nil || snapshot.FieldValues["Priority"] != "p1" || !slices.Equal(order(), before) {
		t.Fatalf("after hand edit, issue fields = %v, error = %v, work order = %v, want %v",
			snapshot.FieldValues, err, order(), before)
	}

	f.repo.fieldValues["Priority"] = "P0"
	pass([]string{"maintainer", "priority/p0"}, []string{"label:priority/p0", "unlabel:priority/p1"})
	delete(f.repo.fieldValues, "Priority")
	pr.Labels = append(pr.Labels, "priority/p1")
	pass([]string{"maintainer"}, []string{"unlabel:priority/p0", "unlabel:priority/p1"})
}

// Reject treating a missing field as a cleared option or writing display
// labels for a target that has not opted in.
func TestWorkItemSkipsPriorityLabelWrites(t *testing.T) {
	for _, name := range []string{"missing field", "missing option", "no configuration", "closed pull request"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			configurePriorityDisplay(f, fixtureTarget)
			f.openCIHead()
			pr := &f.repo.prs[0]
			want := []string{"maintainer", "priority/p0"}
			switch name {
			case "missing field":
				f.repo.issueFields = nil
				f.repo.fieldValues = nil
			case "missing option":
				f.repo.issueFields[0].Options = []string{"p1"}
			case "no configuration":
				if err := f.store.RecordTarget([]byte(fixtureTarget), defaultHead); err != nil {
					t.Fatal(err)
				}
				f.repo.fieldValues["Priority"] = "p0"
				want = []string{"maintainer"}
			case "closed pull request":
				pr.State = "CLOSED"
			}
			pr.Labels = slices.Clone(want)
			f.pass()
			if len(f.repo.writes) != 0 || !slices.Equal(pr.Labels, want) {
				t.Fatalf("writes = %v, labels = %v", f.repo.writes, pr.Labels)
			}
		})
	}
}

// Reject writing a mismatch before all hold sources have been observed.
func TestWorkItemDefersPriorityLabelsDuringHold(t *testing.T) {
	for _, source := range []string{"issue label", "pull request label", "recorded hold", "recorded hold on closed issue"} {
		t.Run(source, func(t *testing.T) {
			f := setup(t)
			configurePriorityDisplay(f, fixtureTarget)
			f.openCIHead()
			pr := &f.repo.prs[0]
			pr.Labels = []string{"priority/p0"}
			var releaseHold func()
			switch source {
			case "issue label":
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
			case "pull request label":
				pr.Labels = append(pr.Labels, issues.ActionNeededLabel)
			case "recorded hold", "recorded hold on closed issue":
				releaseHold = f.recordSpendHold()
				if source == "recorded hold on closed issue" {
					f.repo.state = "CLOSED"
				}
			}
			before := slices.Clone(pr.Labels)
			f.pass()
			if len(f.repo.writes) != 0 || !slices.Equal(pr.Labels, before) {
				t.Fatalf("while held, writes = %v, labels = %v, want %v", f.repo.writes, pr.Labels, before)
			}
			switch source {
			case "issue label":
				delete(f.repo.liveLabels, issues.ActionNeededLabel)
			case "pull request label":
				pr.Labels = []string{"priority/p0"}
			case "recorded hold", "recorded hold on closed issue":
				releaseHold()
			}
			f.pass()
			f.pass()
			if !slices.Equal(pr.Labels, []string{"priority/p1"}) ||
				!slices.Equal(f.repo.writes, []string{"label:priority/p1", "unlabel:priority/p0"}) {
				t.Fatalf("after release, writes = %v, labels = %v", f.repo.writes, pr.Labels)
			}
		})
	}
}

func (f *fixture) recordSpendHold() (release func()) {
	f.t.Helper()
	key := controlplane.Key{Kind: controlplane.Decision, ID: "hold/7/spend/cap"}
	write := func(phase string, revision int64) {
		f.t.Helper()
		if _, err := f.store.Write(f.t.Context(), key, controlplane.Change{
			ExpectedRevision: revision,
			Phase:            phase,
			Cause:            phase,
			Data:             json.RawMessage(`{"request":{"Number":7,"Category":"spend","Cause":"cap"}}`),
		}); err != nil {
			f.t.Fatal(err)
		}
	}
	write("held", 0)
	return func() { write("released", 1) }
}

// A newly held issue must block priority writes even when the cache still
// shows it as unheld. After release the display labels must catch up.
func TestWorkItemChecksLiveIssueBeforeWritingPriorityLabels(t *testing.T) {
	f := setup(t)
	configurePriorityDisplay(f, fixtureTarget)
	f.openCIHead()
	f.repo.cachedLabels = map[string]github.Attribution{}
	f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
	f.rejectStaleIssuePass("admitted")
	f.pass()
	f.phase(WaitMaintainer)
	f.noGrant()
	if len(f.repo.writes) != 0 {
		t.Fatalf("label writes while held = %v", f.repo.writes)
	}
	delete(f.repo.liveLabels, issues.ActionNeededLabel)
	f.pass()
	if !slices.Equal(f.repo.writes, []string{"label:priority/p1"}) {
		t.Fatalf("label writes after release = %v", f.repo.writes)
	}
}
