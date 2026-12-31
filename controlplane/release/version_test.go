package release

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/target"
)

func (f *fixture) takeVersion(ctx context.Context, rec *storedRelease, branch target.Template) error {
	if rec.Version != "" {
		return f.reconciler.takeVersion(ctx, rec, branch, nil, "")
	}
	milestone, milestones, err := f.releaseMilestone(ctx, rec.Milestone)
	if err != nil {
		return err
	}
	if restored, err := f.recoverMilestoneVersion(ctx, rec, milestone.Title); restored || err != nil {
		return err
	}
	return f.reconciler.takeVersion(ctx, rec, branch, milestones, "")
}

const (
	versionBranch = target.Template("release/{version}")
	decemberTags  = "/repos/o/r/git/matching-refs/tags/v2026.12."
	releaseHeads  = "/repos/o/r/git/matching-refs/heads/release/"
	milestoneList = "/repos/o/r/milestones"
)

func (f *fixture) saveVersionRecord(milestone int) storedRelease {
	f.t.Helper()
	rec := storedRelease{Record: Record{Key: fmt.Sprintf("%d-0", milestone), Milestone: milestone}}
	if err := rec.save(f.t.Context(), f.store, Working, "release ready to cut"); err != nil {
		f.t.Fatal(err)
	}
	return rec
}

func (f *fixture) versionIs(rec storedRelease, want string) {
	f.t.Helper()
	saved, err := read(f.t.Context(), f.store, rec.key())
	if err != nil {
		f.t.Fatal(err)
	}
	phase := Working
	if want != "" {
		phase = Cutting
	}
	if rec.Version != want || saved.Version != want || saved.row.Phase != string(phase) {
		f.t.Fatalf("version = %q in memory, %q in store, phase %q, want %q in both and %q phase",
			rec.Version, saved.Version, saved.row.Phase, want, phase)
	}
}

func TestTakeVersionCountsAllSources(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		tag, branch, milestone int
	}{
		{"December example", 1, 2, 3},
		{"tag highest", 3, 1, 2},
		{"branch highest", 2, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.api.Refs = []string{
				fmt.Sprintf("refs/tags/v2026.12.%d-rc.2", tc.tag),
				fmt.Sprintf("refs/heads/release/2026.12.%d", tc.branch),
			}
			f.api.Milestones = []githubtest.TestMilestone{
				{Number: 1, Title: milestoneTitle},
				{Number: 2, Title: fmt.Sprintf("v2026.12.%d", tc.milestone), Closed: true},
			}
			f.api.PageSize = 1
			rec := f.saveVersionRecord(1)
			if err := f.takeVersion(t.Context(), &rec, versionBranch); err != nil {
				t.Fatal(err)
			}
			f.versionIs(rec, "2026.12.4")
		})
	}
}

func TestTakeVersionMatchesCalendarNames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		now    time.Time
		branch target.Template
		refs   []string
		title  string
		want   string
	}{
		{
			name: "numeric patch order",
			refs: []string{"refs/tags/v2026.12.9", "refs/tags/v2026.12.10"},
			want: "2026.12.11",
		},
		{
			name:  "other months and years",
			now:   time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
			refs:  []string{"refs/tags/v2026.12.3", "refs/tags/v2026.10.1", "refs/tags/v2025.1.5", "refs/heads/release/2026.10.2"},
			title: "v2026.12.3",
			want:  "2026.1.0",
		},
		{
			name: "near misses and invalid patches",
			refs: []string{
				"refs/tags/v2026.12.7x",
				"refs/tags/v2026.12.09",
				"refs/tags/v2026.12.999999999999999999999",
				"refs/heads/release/2026.12.9-fix",
				"refs/heads/release/2026.12.9/x",
			},
			title: "v2026.12.8-rc.1",
			want:  "2026.12.0",
		},
		{
			name: "UTC rollover",
			now:  time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("UTC-5", -5*3600)),
			refs: []string{"refs/tags/v2026.12.3"},
			want: "2027.1.0",
		},
		{
			name:   "configured branch pattern",
			branch: "rel-{version}-line",
			refs:   []string{"refs/heads/rel-2026.12.5-line", "refs/heads/release/2026.12.9"},
			want:   "2026.12.6",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			now := tc.now
			if now.IsZero() {
				now = f.now()
			}
			reads := 0
			f.now = func() time.Time {
				reads++
				return now
			}
			branch := tc.branch
			if branch == "" {
				branch = versionBranch
			}
			f.api.Refs = tc.refs
			f.api.Milestones = []githubtest.TestMilestone{{Number: 1, Title: milestoneTitle}}
			if tc.title != "" {
				f.api.Milestones = append(f.api.Milestones, githubtest.TestMilestone{Number: 2, Title: tc.title})
			}
			rec := f.saveVersionRecord(1)
			if err := f.takeVersion(t.Context(), &rec, branch); err != nil {
				t.Fatal(err)
			}
			f.versionIs(rec, tc.want)
			if reads != 1 {
				t.Errorf("clock read %d times, want once", reads)
			}
		})
	}
}

func TestTakeVersionRetriesFailedLists(t *testing.T) {
	for _, list := range []struct{ path, description string }{
		{milestoneList, "milestones"},
		{decemberTags, "tags"},
		{releaseHeads, "branches"},
	} {
		for _, code := range []int{http.StatusInternalServerError, http.StatusNotFound} {
			t.Run(fmt.Sprintf("%s HTTP %d", list.description, code), func(t *testing.T) {
				f := setup(t)
				f.api.Refs = []string{"refs/tags/v2026.12.1-rc.2", "refs/heads/release/2026.12.2"}
				f.api.Milestones = []githubtest.TestMilestone{
					{Number: 1, Title: milestoneTitle},
					{Number: 2, Title: "v2026.12.3", Closed: true},
				}
				f.api.ListStatus[list.path] = code
				rec := f.saveVersionRecord(1)
				err := f.takeVersion(t.Context(), &rec, versionBranch)
				var status *github.StatusError
				if !errors.As(err, &status) || status.Status != code || !strings.Contains(err.Error(), list.description) {
					t.Fatalf("take version error = %v, want HTTP %d from %s", err, code, list.description)
				}
				f.versionIs(rec, "")

				f.api.Mu.Lock()
				delete(f.api.ListStatus, list.path)
				f.api.Mu.Unlock()
				if err := f.takeVersion(t.Context(), &rec, versionBranch); err != nil {
					t.Fatal(err)
				}
				f.versionIs(rec, "2026.12.4")
			})
		}
	}
}

func TestTakeVersionKeepsCheckpoint(t *testing.T) {
	f := setup(t)
	f.api.Milestones = []githubtest.TestMilestone{{Number: 1, Title: milestoneTitle}}
	rec := f.saveVersionRecord(1)
	if err := f.takeVersion(t.Context(), &rec, versionBranch); err != nil {
		t.Fatal(err)
	}
	f.versionIs(rec, "2026.12.0")

	f.advance(45 * 24 * time.Hour)
	f.api.Mu.Lock()
	f.api.Refs = []string{"refs/tags/v2027.1.9"}
	f.api.ListStatus[milestoneList] = http.StatusInternalServerError
	f.api.Mu.Unlock()
	saved, err := read(t.Context(), f.store, rec.key())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.takeVersion(t.Context(), &saved, versionBranch); err != nil {
		t.Fatal(err)
	}
	f.versionIs(saved, "2026.12.0")
	if saved.row.Revision != rec.row.Revision {
		t.Errorf("repeat wrote revision %d, want %d", saved.row.Revision, rec.row.Revision)
	}
}

func TestTakeVersionRecoversFromMilestone(t *testing.T) {
	f := setup(t)
	f.replaceStore()
	f.advance(45 * 24 * time.Hour)
	f.api.Milestones = []githubtest.TestMilestone{
		{Number: 2, Title: "v2027.1.8"},
		{Number: 1, Title: "v2026.12.4", Closed: true},
	}
	f.api.Refs = []string{"refs/tags/v2027.1.9"}
	f.api.ListStatus["/repos/o/r/git/matching-refs/tags/v2027.1."] = http.StatusInternalServerError
	f.api.ListStatus[releaseHeads] = http.StatusInternalServerError
	rec := f.saveVersionRecord(1)
	if err := f.takeVersion(t.Context(), &rec, versionBranch); err != nil {
		t.Fatal(err)
	}
	f.versionIs(rec, "2026.12.4")
}

func TestTakeVersionRequiresItsMilestone(t *testing.T) {
	f := setup(t)
	f.api.Milestones = []githubtest.TestMilestone{{Number: 2, Title: "v2026.12.3"}}
	rec := f.saveVersionRecord(1)
	if err := f.takeVersion(t.Context(), &rec, versionBranch); err == nil {
		t.Fatal("took a version for a missing milestone")
	}
	f.versionIs(rec, "")
}

func TestTakeVersionClearsFailedCheckpoint(t *testing.T) {
	f := setup(t)
	f.api.Milestones = []githubtest.TestMilestone{{Number: 1, Title: milestoneTitle}}
	stale := f.saveVersionRecord(1)
	current := stale
	current.HoldSequence++
	if err := current.save(t.Context(), f.store, Working, "updated release"); err != nil {
		t.Fatal(err)
	}
	if err := f.takeVersion(t.Context(), &stale, versionBranch); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("stale checkpoint error = %v, want a store conflict", err)
	}
	f.versionIs(stale, "")
	if stale.CutMoves != nil || stale.CutRevision != "" {
		t.Fatalf("failed checkpoint left cut state in memory: %+v", stale)
	}
}

func TestTakeVersionRejectsPatchOverflow(t *testing.T) {
	f := setup(t)
	f.api.Milestones = []githubtest.TestMilestone{{Number: 1, Title: milestoneTitle}}
	f.api.Refs = []string{fmt.Sprintf("refs/tags/v2026.12.%d", math.MaxInt)}
	rec := f.saveVersionRecord(1)
	if err := f.takeVersion(t.Context(), &rec, versionBranch); err == nil {
		t.Fatal("took a version after the highest representable patch")
	}
	f.versionIs(rec, "")
}
