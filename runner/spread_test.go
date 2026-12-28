package runner

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
	"google.golang.org/protobuf/proto"
)

// Reject reads from the current ref instead of the lease's pins, counting
// the stack parent's edits, and treating a truncated window as a measurement.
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
		End: end, ConfigCommit: repo.main, Paths: targetConfig.SpreadPaths(), Settings: targetConfig.Spread,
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
		if got := submit(&apiv1.SyncRequest{}).GetGranted(); len(got) != 0 {
			t.Fatalf("granted a spread read without runner support: %v", got)
		}
		answer := submit(requestOnce(t, r))
		if got := answer.GetGranted(); len(got) != 1 || got[0].GetKind() != apitransport.KindSpread ||
			got[0].GetWorkItem() != req.ID() || len(got[0].GetSlots()) != 0 ||
			got[0].GetCheck() != nil || got[0].GetEnvironment() != nil {
			t.Fatalf("wrong mechanical spread grant: %v", got)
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
	read(req, &w)
	if len(w.Evidence) != 1 || len(w.Findings) != 1 || len(w.Evidence[0].Changes) == 0 {
		t.Fatalf("window evidence = %+v", w)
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
	req.Finding = &spread.Finding{Revision: before, Key: spread.Key{Measure: spread.Hot, Path: "a.go"}}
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
	if refs() != originalRefs || sys.mints.Load() != 0 {
		t.Fatal("spread lease changed remote refs or requested a push token")
	}
}

func TestSpreadLeaseRejectsMalformedOrMismatchedInput(t *testing.T) {
	req := spreadread.Request{
		Mode: spreadread.History, End: strings.Repeat("a", 40), ConfigCommit: strings.Repeat("b", 40),
		Settings: spread.Defaults(), Paths: target.SpreadPaths{Code: []string{"**"}}, Limit: 1,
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
				AttemptId: pushTestAttempt, WorkItem: req.ID(), StartHead: tc.head,
				ConfigCommit: req.ConfigCommit, SpreadRequest: tc.data,
			}, nil)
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
	_, err := measureSpread(git, spreadread.Request{
		Mode: spreadread.History, End: end, Limit: 2,
	})
	if !errors.Is(err, gitdiff.ErrIncompleteHistory) {
		t.Fatalf("spread history returned %v at a shallow boundary", err)
	}
}
