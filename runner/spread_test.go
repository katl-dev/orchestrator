package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// Reject reads from the current ref instead of the lease's pins, counting
// the stack parent's edits, taking the wrong parent of a squash, treating a truncated window as a measurement,
// and losing checked sites on the way to the evidence reader.
// Run through the real runner scheduler, Sync transport and attempt store.
func TestSpreadLeaseReadsPinnedMirror(t *testing.T) {
	repo := testRepo(t)
	repo.commit(t, "main", map[string]string{"a.go": "timeout=10\n", "b.go": "timeout=10\n", "stack.go": "old\n"})
	before := repo.commit(t, "main", map[string]string{"a.go": "timeout=11\n"})
	correction := repo.commit(t, "main", map[string]string{"a.go": "timeout=12\n"})
	first := repo.commit(t, "main", map[string]string{"a.go": "timeout=13\n"})
	end := repo.commit(t, "main", map[string]string{"a.go": "timeout=19\n", "b.go": "timeout=19\n"})
	parent := repo.commit(t, "stack", map[string]string{"stack.go": "new\n"})
	fixtureGit(t, repo.source, "checkout", "-b", "topic", parent)
	head := repo.commitCurrent(t, "topic", map[string]string{"a.go": "timeout=20\n", "b.go": "timeout=20\n"})
	fixtureGit(t, repo.source, "checkout", "stack")
	base := repo.commitCurrent(t, "stack", map[string]string{"b.go": "timeout=21\n"})
	fixtureGit(t, repo.source, "checkout", "main")
	latest := repo.commit(t, "main", map[string]string{"b.go": "timeout=22\n"})
	oldLine, newLine := strings.Repeat("x", 180_000)+"\n", strings.Repeat("y", 180_000)+"\n"
	largeBase := repo.commit(t, "main", map[string]string{"a.go": oldLine, "b.go": oldLine})
	largeHead := repo.commit(t, "main", map[string]string{"a.go": newLine, "b.go": newLine})
	structural := buildStructuralSpreadHistory(t, repo)
	refs := func() string { return fixtureGit(t, repo.remote, "show-ref") }
	originalRefs := refs()

	sys := startLeaseSystem(t, `
[paths]
code = ["**/*.go"]
[spread]
window = 2
stride = 1
repeat_files = 2
together_count = 2
test_count = 2
hot_percent = 75
decision_files = 3
gain_count = 2
unit_percent = 60
unit_growth = 2
group_count = 2
group_overlap_percent = 12
`)
	cfg := runnerConfig(t, sys.client, "a-token", unexpectedGateHarness{t: t})
	cfg.Remote = repo.remote
	cfg.Slots = nil
	r := testRunner(t, cfg)
	r.units = nil
	r.nix = func(context.Context, []string, io.Writer) ([]byte, error) {
		t.Error("spread lease ran Nix")
		return nil, nil
	}
	r.loadRole = func(name string) (*roles.Template, error) {
		t.Errorf("spread lease looked up role %q", name)
		return nil, nil
	}
	targetConfig, _, _ := sys.store.Target()
	frozen := spreadread.Request{
		End:          end,
		ConfigCommit: repo.main,
		Paths:        targetConfig.SpreadPaths(),
		Settings:     targetConfig.Spread,
	}

	submit := func(request *apiv1.SyncRequest) *apiv1.SyncResponse {
		t.Helper()
		call, cancel := r.apiContext(t.Context())
		defer cancel()
		reply, err := sys.client.Sync(call, request)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	read := func(req spreadread.Request, result any) spreadread.Report {
		t.Helper()
		job := controlplane.Job{Grant: controlplane.Grant{
			Inputs: controlplane.LeaseInputs{KindInputs: controlplane.SpreadInputs{Request: req}},
		}}
		if err := sys.leases.Want(job); err != nil {
			t.Fatal(err)
		}
		if got := submit(&apiv1.SyncRequest{SupportsSpread: true}).GetGranted(); len(got) != 0 {
			t.Fatalf("granted a structural read to a runner advertising the old contract: %v", got)
		}
		answer := submit(requestOnce(t, r))
		if got := answer.GetGranted(); len(got) != 1 || got[0].GetKind() != apitransport.KindSpread ||
			got[0].GetWorkItem() != req.ID() || len(got[0].GetSlots()) != 0 ||
			got[0].GetCheck() != nil || got[0].GetEnvironment() != nil {
			t.Fatalf("wrong mechanical spread grant: %v", got)
		}
		if got, err := spreadread.Decode(answer.GetGranted()[0].GetSpreadRequest()); err != nil || !reflect.DeepEqual(got, req) {
			t.Fatalf("grant did not preserve pinned inputs: %+v, %v", got, err)
		}
		receiveOnce(t, r, answer)
		waitForAttempts(t, r)
		wire := requestOnce(t, r)
		if len(wire.GetAttempts()) != 1 || len(wire.GetPushes()) != 0 || wire.GetPushWanted() {
			t.Fatalf("wrong spread reports: %v", wire)
		}
		report := wire.GetAttempts()[0]
		id := report.GetAttemptId()
		bad := proto.CloneOf(wire)
		if bad.Attempts[0].GetResult().GetSpread() == nil {
			t.Fatalf("missing spread report: %v", report)
		}
		bad.Attempts[0].Result.Spread.ReadId = "wrong-read"
		got := submit(bad)
		if len(got.GetAcknowledged()) != 0 || len(got.GetRenewed()) != 1 {
			t.Fatalf("mismatched report was not treated as a heartbeat: %v", got)
		}
		answer = submit(wire)
		if !slices.Equal(answer.GetAcknowledged(), []string{id}) {
			t.Fatalf("spread result not acknowledged: %v", answer)
		}
		key := controlplane.Key{Kind: controlplane.Attempt, ID: id}
		saved, err := sys.store.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		if got := submit(wire); !slices.Equal(got.GetAcknowledged(), []string{id}) {
			t.Fatalf("duplicate result not acknowledged: %v", got)
		}
		again, err := sys.store.Get(t.Context(), key)
		if err != nil || again.Revision != saved.Revision {
			t.Fatalf("duplicate result changed revision from %d to %d: %v", saved.Revision, again.Revision, err)
		}
		receiveOnce(t, r, answer)
		record, err := sys.store.Attempt(t.Context(), id)
		if err != nil || record.State != measures.StateSettled || record.Settlement != measures.SettlementApplied ||
			record.SpreadResult == nil || len(record.Usage) != 0 || record.WritesBranch {
			t.Fatalf("spread attempt did not settle mechanically: %+v, %v", record, err)
		}
		page := *record.SpreadResult
		if result != nil {
			if err := spreadread.Assemble(req, []spreadread.Report{page}, result); err != nil {
				t.Fatalf("assemble %s: %v (%s)", req.Mode, err, page.Incomplete)
			}
		}
		return page
	}

	git := func(args ...string) ([]byte, error) {
		return runGitRawInput(t.Context(), nil, nil, append([]string{"--git-dir", repo.remote}, args...)...)
	}
	req := frozen
	req.Mode, req.End, req.Base = spreadread.Head, head, base
	var h spreadread.HeadResult
	read(req, &h)
	wantHead, err := spread.MeasureHead(git, parent, head, req.Paths.Classify, req.Settings)
	if err != nil || len(wantHead.Candidates) != 1 || h.MergeBase != parent || !reflect.DeepEqual(h.Head, wantHead) {
		t.Fatalf("stack head result = %+v, want %+v: %v", h, wantHead, err)
	}
	merged := frozen
	merged.Mode, merged.End, merged.Merged = spreadread.Head, end, true
	var squash spreadread.HeadResult
	read(merged, &squash)
	if squash.MergeBase != first || squash.Head.Revision != end || len(squash.Head.Paths) != 2 {
		t.Fatalf("merged spread must compare the squash against its own parent: %+v", squash)
	}

	req = frozen
	req.Mode = spreadread.Window
	var w spreadread.WindowResult
	read(req, &w)
	changes, err := spread.ReadWindow(git, end, req.Settings.Window, req.Paths.Classify)
	if err != nil {
		t.Fatal(err)
	}
	wantWindow, err := spread.MeasureWindow(changes, req.Settings)
	if err != nil || !reflect.DeepEqual(w.Signals, wantWindow.Signals) || !reflect.DeepEqual(w.Files, wantWindow.Files) ||
		!reflect.DeepEqual(w.Steps, []gitdiff.FirstParentStep{{Commit: first, Parent: correction}, {Commit: end, Parent: first}}) {
		t.Fatalf("window results differ from the shared pinned measure: %+v, %v", w, err)
	}
	req.Keys, req.Evidence = []spread.Key{{Measure: spread.Hot, Path: "a.go"}}, true
	const choice = "Use the same timeout"
	account := spread.CaptureAuthorAccount([]roles.DecisionGroup{{
		Decision: choice,
		Sites:    []roles.DecisionSite{{Path: "a.go", Line: 1}},
	}}, func(roles.DecisionSite) string { return "timeout=19" })
	req.Decisions = map[string][]spread.CheckedDecision{end: account.Groups}
	read(req, &w)
	if len(w.Evidence) != 1 || len(w.Findings) != 1 || len(w.Evidence[0].Changes) == 0 {
		t.Fatalf("window evidence = %+v", w)
	}
	newestExample := w.Evidence[0].Changes[0]
	if newestExample.Commit != end || len(newestExample.Paths) == 0 ||
		newestExample.Paths[0].Path != "a.go" || newestExample.Paths[0].AuthorLine != 1 ||
		newestExample.Paths[0].AuthorChoice != choice {
		t.Fatalf("window evidence lost the checked site on %s: %+v", end, newestExample)
	}

	// Read the pinned first-parent chain in two bounded leases. The
	// controller can recover each missed stride without jumping to latest.
	req = frozen
	req.Mode, req.End, req.Limit = spreadread.History, latest, 2
	var newest, older spreadread.HistoryResult
	read(req, &newest)
	req.End = newest.Next
	read(req, &older)
	if len(newest.Steps) != 2 || len(older.Steps) != 2 ||
		newest.Steps[0].Commit != latest || newest.Steps[1].Commit != end ||
		older.Steps[0].Commit != first || older.Steps[1].Commit != correction {
		t.Fatalf("first-parent pages lost a stride: %v %v", newest, older)
	}

	req = frozen
	req.Mode, req.Base, req.Limit = spreadread.Movement, before, 3
	var movement []spread.Change
	read(req, &movement)
	if len(movement) != 3 || movement[0].Parent != before || movement[0].Commit != correction || movement[2].Commit != end {
		t.Fatalf("cursor movement lost a first-parent step: %v", movement)
	}

	req.Mode, req.Limit = spreadread.Comparison, 4
	finding := spreadread.PinFinding(spread.Finding{Revision: before, Key: spread.Key{Measure: spread.Hot, Path: "a.go"}})
	req.Finding = &finding
	var comparison spreadread.ComparisonResult
	read(req, &comparison)
	if comparison.Comparison.Before.End != before || comparison.Comparison.After.End != end ||
		comparison.Comparison.Before.Support != 2 || comparison.Comparison.After.Support != 2 ||
		!slices.Equal(comparison.AfterSupport.Affected, []int{0, 1}) || comparison.After[0].Commit != first {
		t.Fatalf("comparison included the correction or lost support: %+v", comparison)
	}
	req.Limit = 3
	if p := read(req, nil); p.Incomplete == "" || len(p.Data) != 0 {
		t.Fatalf("truncated comparison looked complete: %+v", p)
	}
	req = frozen
	req.Mode, req.End = spreadread.Window, repo.main
	if p := read(req, nil); p.Incomplete == "" || len(p.Data) != 0 {
		t.Fatalf("short window looked complete: %+v", p)
	}

	req = frozen
	req.Mode, req.Base, req.End = spreadread.Head, largeBase, largeHead
	pages := []spreadread.Report{read(req, nil)}
	if pages[0].Size <= spreadread.PageBytes {
		t.Fatal("large head did not exercise independent page leases")
	}
	for remaining := pages[0].Size - len(pages[0].Data); remaining > 0; {
		req.Page++
		page := read(req, nil)
		if page.Incomplete != "" || len(page.Data) == 0 {
			t.Fatalf("large head lost page %d: %s", req.Page, page.Incomplete)
		}
		pages = append(pages, page)
		remaining -= len(page.Data)
	}
	if err := spreadread.Assemble(req, pages, &h); err != nil || len(h.Head.Identities) != 1 ||
		len(h.Head.Identities[0].Edit.Before) != len(oldLine)-1 {
		t.Fatalf("large read lost its full measured identity: %v", err)
	}
	checkStructuralSpread(t, r, git, read, frozen, structural)
	if refs() != originalRefs || sys.mints.Load() != 0 {
		t.Fatal("spread lease changed remote refs or requested a push token")
	}
}

type structuralSpreadHistory struct {
	base, origin, moved, end string
}

func buildStructuralSpreadHistory(t *testing.T, repo repoFixture) structuralSpreadHistory {
	t.Helper()
	for _, dir := range []string{"old", "new", "parts", "source", "call", "gain"} {
		if err := os.Mkdir(filepath.Join(repo.source, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stable := "stable one\nstable two\nstable three\nstable four\nstable five\nstable six\nstable seven\nstable eight\nstable nine\nstable ten\n"
	extracted := "extract one\nextract two\nextract three\nextract four\n"
	base := repo.commit(t, "main", map[string]string{
		"old/a.go":         stable + "timeout=10\n",
		"old/b.go":         "old b\ntimeout=10\n",
		"call/use_test.go": "import \"module/old\"\ntimeout=10\n",
		"source/split.go":  "kept\n" + extracted,
		"gain/a.go":        "a\n",
		"gain/b.go":        "b\n",
		"gain/c.go":        "c\n",
	})
	repo.commit(t, "main", map[string]string{
		"old/a.go":  stable + "timeout=11\n",
		"old/b.go":  "old b\ntimeout=11\n",
		"gain/a.go": "a\nadd route\n",
		"gain/b.go": "b\nextend table\n",
		"gain/c.go": "c\nnew handler\n",
	})
	origin := repo.commit(t, "main", map[string]string{
		"old/a.go":         stable + "timeout=12\n",
		"old/b.go":         "old b\ntimeout=12\n",
		"call/use_test.go": "import \"module/old\"\ntimeout=12\n",
		"gain/a.go":        "a\nadd route\nawait reply\n",
		"gain/b.go":        "b\nextend table\nadd label\n",
		"gain/c.go":        "c\nnew handler\nupdate registry\n",
	})
	fixtureGit(t, repo.source, "rm", "old/a.go", "old/b.go")
	moved := repo.commit(t, "main", map[string]string{
		"new/a.go":           stable + "timeout=13\nregister a\n",
		"new/b.go":           "old b\ntimeout=12\n",
		"call/use_test.go":   "import \"module/new\"\ntimeout=13\n",
		"source/split.go":    "kept\nregister source\n",
		"parts/extracted.go": extracted + "register extraction\n",
	})
	repo.commit(t, "main", map[string]string{"new/a.go": stable + "timeout=14\nregister a\n"})
	end := repo.commit(t, "main", map[string]string{"new/b.go": "old b\ntimeout=14\n"})
	return structuralSpreadHistory{base: base, origin: origin, moved: moved, end: end}
}

// Reject deriving movement from residual paths, truncating a cohort to its
// examples, or using the after-window cohort to measure an earlier finding.
func checkStructuralSpread(t *testing.T, r *Runner, git func(...string) ([]byte, error),
	read func(spreadread.Request, any) spreadread.Report, frozen spreadread.Request, pins structuralSpreadHistory,
) {
	t.Helper()
	req := frozen
	req.Mode, req.Base, req.End, req.Prior = spreadread.Head, pins.origin, pins.moved, pins.origin
	account := spread.CaptureAuthorAccount([]roles.DecisionGroup{{
		Decision: "Register the extracted responsibilities",
		Sites: []roles.DecisionSite{
			{Path: "new/a.go", Line: 12},
			{Path: "parts/extracted.go", Line: 5},
			{Path: "source/split.go", Line: 2},
		},
	}}, func(site roles.DecisionSite) string {
		return map[string]string{
			"new/a.go":           "register a",
			"parts/extracted.go": "register extraction",
			"source/split.go":    "register source",
		}[site.Path]
	})
	account.Revision = pins.moved
	req.Account = &account
	var h spreadread.HeadResult
	read(req, &h)
	want, err := spread.MeasureHead(git, pins.origin, pins.moved, req.Paths.Classify, req.Settings, account)
	if err != nil || !reflect.DeepEqual(h.Head, want) || len(want.Identities) != 2 ||
		len(want.Structure.Moves) != 2 || !want.Structure.Moves[0].Edited || len(want.Structure.Splits) != 1 ||
		len(want.Structure.Directories) != 1 || len(want.Structure.NameEdits) != 1 {
		t.Fatalf("mixed head did not reproduce the shared reader: %+v, %v", h.Head, err)
	}
	_, context, err := (spread.ReviewEvidence{Head: &want, End: pins.moved, Settings: req.Settings}).Render(nil, 0)
	if err != nil || len(h.Citations) != len(context.Candidates) {
		t.Fatalf("missing mixed-head citations: %v, %v", h.Citations, err)
	}
	for i, candidate := range context.Candidates {
		if h.Citations[i].ID != candidate.ID || !reflect.DeepEqual(h.Citations[i].Sites, candidate.Sites) {
			t.Fatalf("head citations differ from the evidence renderer: %+v, %+v", h.Citations[i], candidate)
		}
	}
	for _, identity := range want.Identities {
		finding := h.Finding(identity.ID)
		if finding == nil || finding.Revision != pins.moved || finding.Key != identity.Key || finding.Head != identity.Kind {
			t.Fatalf("head finding lost the complete cohort for %s: %+v", identity.ID, finding)
		}
	}
	if !slices.Equal(h.ChangedDirectories, []string{"call", "new", "old", "parts", "source"}) ||
		!slices.Equal(h.MovementDirectories, []string{"new", "old", "parts", "source"}) {
		t.Fatalf("wrong directories for overlap: %v, %v", h.ChangedDirectories, h.MovementDirectories)
	}
	var measuredPaths []string
	for _, p := range h.Head.Paths {
		measuredPaths = append(measuredPaths, p.Path)
	}
	gatePaths, err := r.gateChangedPaths(t.Context(), req.Base, req.End)
	if err != nil || !slices.Equal(measuredPaths, gatePaths) || len(gatePaths) <= len(h.Head.RemainingPaths) {
		t.Fatalf("spread removed full path facts: %v, gate paths %v: %v", measuredPaths, gatePaths, err)
	}
	if h.PriorMovement == nil || h.PriorMovement.Parent != pins.origin || h.PriorMovement.Commit != pins.moved {
		t.Fatalf("head movement lost its pins: %+v", h.PriorMovement)
	}
	names := []spread.Name{{Path: "old", Revision: pins.origin, Unit: true}, {Path: "source/split.go", Revision: pins.origin}}
	translation := spread.NewTranslation(h.Head.Revision, []spread.Change{*h.PriorMovement})
	links, _ := translation.FollowCohort(names)
	if links[0].Name.Path != "new" || links[1].Name.State != spread.Retired || len(links[1].Successors) != 2 {
		t.Fatalf("wrong unit or split translation: %+v", links)
	}
	req.Prior = strings.Repeat("f", len(req.Prior))
	if p := read(req, nil); p.Incomplete == "" || len(p.Data) != 0 {
		t.Fatalf("missing prior head looked complete: %+v", p)
	}

	req = frozen
	req.Mode, req.End = spreadread.Window, pins.origin
	req.Keys = []spread.Key{{Measure: spread.UnitShare, Path: "old", Unit: true}}
	var origin spreadread.WindowResult
	read(req, &origin)
	finding := origin.Findings[0]
	originalFiles := finding.UnitFiles[0]
	if finding.Revision != pins.origin || len(originalFiles) != 2 || origin.Units[0].Before != 2 || origin.Units[0].After != 2 {
		t.Fatalf("missing original inventory on keyed read: %+v", origin)
	}
	req.End = pins.base
	var outside spreadread.WindowResult
	read(req, &outside)
	req.Mode, req.Base, req.End, req.Limit = spreadread.Comparison, pins.origin, pins.end, 4
	req.Keys, req.Finding = nil, &finding
	var comparison spreadread.ComparisonResult
	read(req, &comparison)
	wantUnit := spread.Key{Measure: spread.UnitShare, Path: "new", Unit: true}
	after := comparison.Comparison.After
	if after.Measure == nil || after.Measure.Key != wantUnit || after.Measure.Count != 2 ||
		!slices.Equal(comparison.AfterSupport.Affected, []int{0, 1}) || len(comparison.Comparison.Movement) != 1 {
		t.Fatalf("comparison lost its original unit cohort: %+v", comparison)
	}
	beforeWindow, err := spreadWindow(git, req, req.Base)
	if err != nil {
		t.Fatal(err)
	}
	afterWindow, err := spreadWindow(git, req, req.End)
	if err != nil {
		t.Fatal(err)
	}
	sharedComparison, err := spread.CompareCorrection(git, req.Paths.Classify,
		[]string{pins.end, afterWindow.Changes[0].Commit, pins.moved, pins.origin}, beforeWindow, afterWindow, finding.Finding)
	if err != nil {
		t.Fatal(err)
	}
	gotJSON, err := json.Marshal(comparison.Comparison)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(sharedComparison)
	if err != nil || string(gotJSON) != string(wantJSON) {
		t.Fatalf("comparison differs from shared measurement: %s, want %s: %v", gotJSON, wantJSON, err)
	}
	req.Finding = &outside.Findings[0]
	if p := read(req, nil); p.Incomplete == "" || len(p.Data) != 0 {
		t.Fatalf("finding outside the pinned scan looked complete: %+v", p)
	}

	req = frozen
	req.Mode, req.End, req.Settings.Window = spreadread.Window, pins.end, 5
	var window spreadread.WindowResult
	read(req, &window)
	var gain spread.Signal
	for _, signal := range window.Signals {
		if signal.Key.Measure == spread.GainSet && len(signal.Key.Names(req.End)) == 3 {
			gain = signal
			break
		}
	}
	if gain.Count != 2 || len(window.Movement) != 1 || window.Movement[0].Commit != pins.moved {
		t.Fatalf("window lost structural activity or gain signal: %+v", window)
	}
	req.Keys, req.Evidence = []spread.Key{gain.Key}, true
	read(req, &window)
	changes, err := spread.ReadWindow(git, pins.end, req.Settings.Window, req.Paths.Classify)
	if err != nil {
		t.Fatal(err)
	}
	sharedWindow, err := spread.MeasureWindow(changes, req.Settings)
	if err != nil {
		t.Fatal(err)
	}
	sharedEvidence, err := sharedWindow.Evidence(git, []spread.Signal{sharedWindow.Observation(gain.Key)})
	if err != nil || !reflect.DeepEqual(window.Signals[0], sharedWindow.Observation(gain.Key)) ||
		!reflect.DeepEqual(window.Evidence, sharedEvidence) || len(window.Findings[0].Key.Names(req.End)) != 3 {
		t.Fatalf("gain read differs from shared observation or evidence: %+v, %v", window, err)
	}
	_, context, err = (spread.ReviewEvidence{
		Window:   []spread.WindowReviewCandidate{{ID: "gain", Key: gain.Key, Evidence: sharedEvidence[0]}},
		End:      req.End,
		Settings: req.Settings,
	}).Render(nil, 0)
	if err != nil || !reflect.DeepEqual(window.Citations[0].WindowSites, context.Candidates[0].WindowSites) ||
		!reflect.DeepEqual(window.Citations[0].Sites, context.Candidates[0].Sites) {
		t.Fatalf("window citations differ from the evidence renderer: %+v, %v", window.Citations, err)
	}
}

// Reject losing the checked site before path ordering and excerpt selection,
// or letting author sites change the window's measurements.
func TestSpreadWindowGainEvidenceUsesCheckedDecisions(t *testing.T) {
	repo := testRepo(t)
	const citedPath, citedText, citedLine = "d.go", "register route", 13
	const choice = "Register the same route in each dispatcher"
	padding := strings.Repeat("unchanged\n", 10)
	initial, revised := map[string]string{}, map[string]string{}
	for _, path := range []string{"a.go", "b.go", "c.go", citedPath} {
		initial[path] = path + "\n" + padding + "separator\n" + padding + "end\n"
		revised[path] = path + "\nfirst gain\n" + padding + citedText + "\nseparator\n" + padding + "last gain\nend\n"
	}
	repo.commit(t, "main", initial)
	repo.commit(t, "main", map[string]string{"other.go": "unrelated change\n"})
	end := repo.commit(t, "main", revised)
	git := func(args ...string) ([]byte, error) {
		return runGitRawInput(t.Context(), nil, nil, append([]string{"--git-dir", repo.remote}, args...)...)
	}
	settings := spread.Defaults()
	settings.Window, settings.Stride, settings.TogetherCount, settings.TestCount = 3, 1, 2, 2
	settings.HotPercent = 100
	read := spreadread.Request{
		Mode:         spreadread.Window,
		End:          end,
		ConfigCommit: repo.main,
		Settings:     settings,
		Paths:        target.SpreadPaths{Code: []string{"**/*.go"}},
		Evidence:     true,
	}
	changes, err := spread.ReadWindow(git, end, settings.Window, read.Paths.Classify)
	if err != nil {
		t.Fatal(err)
	}
	account := spread.CaptureAuthorAccount([]roles.DecisionGroup{{
		Decision: choice,
		Sites:    []roles.DecisionSite{{Path: citedPath, Line: citedLine}},
	}}, func(roles.DecisionSite) string { return citedText })
	changes[len(changes)-1].Decisions = account.Groups
	window, err := spread.MeasureWindow(changes, settings)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(window.Signals, func(s spread.Signal) bool { return s.Key.Measure == spread.GainSet && s.Qualifies() })
	if index < 0 {
		t.Fatal("fixture has no qualifying gain set")
	}
	signal := window.Signals[index]
	read.Keys = []spread.Key{signal.Key}
	read.Decisions = map[string][]spread.CheckedDecision{end: account.Groups}
	want, err := window.Evidence(git, []spread.Signal{signal})
	if err != nil {
		t.Fatal(err)
	}
	data, err := read.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := spreadread.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	value, err := measureSpread(git, decoded)
	if err != nil {
		t.Fatal(err)
	}
	got := value.(spreadread.WindowResult)
	if !reflect.DeepEqual(got.Evidence, want) {
		t.Fatalf("window evidence differs from shared reader:\ngot  %+v\nwant %+v", got.Evidence, want)
	}
	if len(got.Evidence) != 1 || len(got.Evidence[0].Changes) == 0 || len(got.Evidence[0].Changes[0].Paths) == 0 {
		t.Fatalf("missing gain set examples: %+v", got.Evidence)
	}
	newest := got.Evidence[0].Changes[0]
	first := newest.Paths[0]
	if newest.Commit != end || first.Path != citedPath || first.AuthorLine != citedLine ||
		first.AuthorChoice != choice || !slices.Contains(first.Lines, "+"+citedText) {
		t.Fatalf("newest gain set example does not lead with the cited addition: %+v", newest)
	}

	decoded.Decisions = nil
	value, err = measureSpread(git, decoded)
	if err != nil {
		t.Fatal(err)
	}
	plain := value.(spreadread.WindowResult)
	if !reflect.DeepEqual(got.Signals, plain.Signals) || !reflect.DeepEqual(got.Findings, plain.Findings) {
		t.Fatal("checked sites changed the window signals or findings")
	}
	if len(plain.Evidence) != 1 || len(plain.Evidence[0].Changes) == 0 || len(plain.Evidence[0].Changes[0].Paths) == 0 ||
		plain.Evidence[0].Changes[0].Paths[0].Path == citedPath {
		t.Fatalf("window evidence without sites did not choose a different first path: %+v", plain.Evidence)
	}

	decoded.Decisions = map[string][]spread.CheckedDecision{repo.main: account.Groups}
	if _, err := measureSpread(git, decoded); err == nil || !strings.Contains(err.Error(), "outside the pinned window") {
		t.Fatalf("commit before the window did not fail the evidence read: %v", err)
	}
}

func TestSpreadLeaseRejectsMalformedOrMismatchedInput(t *testing.T) {
	req := spreadread.Request{
		Mode:         spreadread.History,
		End:          strings.Repeat("a", 40),
		ConfigCommit: strings.Repeat("b", 40),
		Settings:     spread.Defaults(),
		Paths:        target.SpreadPaths{Code: []string{"**"}},
		Limit:        1,
	}
	valid, err := req.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		head string
	}{
		{"malformed", []byte(`{"Mode":"history","Invalid":true}`), req.End},
		{"mismatched head", valid, req.ConfigCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{}
			got := r.prepareSpread(t.Context(), &apiv1.Lease{
				AttemptId:     pushTestAttempt,
				WorkItem:      req.ID(),
				StartHead:     tc.head,
				ConfigCommit:  req.ConfigCommit,
				SpreadRequest: tc.data,
			}, prepareInput{})
			if got.err == nil || got.step != nil {
				t.Fatalf("accepted invalid lease: %+v", got)
			}
		})
	}
}

// A shallow boundary must not be reported as the true end of cursor history.
func TestSpreadHistoryRejectsShallowMirror(t *testing.T) {
	repo := testRepo(t)
	end := repo.commit(t, "main", map[string]string{"new.go": "package fixture\n"})
	dir := t.TempDir()
	mirror := filepath.Join(dir, "mirror.git")
	fixtureGit(t, dir, "clone", "--mirror", "--depth=1", "file://"+repo.remote, mirror)
	git := func(args ...string) ([]byte, error) {
		return runGitRawInput(t.Context(), nil, nil, append([]string{"--git-dir", mirror}, args...)...)
	}
	_, err := measureSpread(git, spreadread.Request{Mode: spreadread.History, End: end, Limit: 2})
	if !errors.Is(err, gitdiff.ErrIncompleteHistory) {
		t.Fatalf("spread history returned %v at a shallow boundary", err)
	}
}
