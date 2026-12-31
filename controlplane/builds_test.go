package controlplane

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/internal/buildidentity"
	"github.com/katl-dev/orchestrator/measures"
)

// Reject reconstructing grant evidence from the runner's latest registration
// or the control plane's current build after a restart.
func TestGrantBuildEvidence(t *testing.T) {
	leases, _ := testLeases(t)
	plane := "sha256:" + strings.Repeat("a", 64)
	runner := "sha256:" + strings.Repeat("b", 64)
	updated := "sha256:" + strings.Repeat("c", 64)
	leases.cfg.ControlPlaneBuild = plane
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "first", Role: "author"}})
	first := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{Build: runner}))

	// Reconnect the same runner with a new build and renew the earlier lease.
	leases = NewLeases(leases.store, LeaseConfig{ControlPlaneBuild: updated, Now: leases.cfg.Now})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "second", Role: "author"}})
	second := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{
		Build:    updated,
		Attempts: []AttemptReport{{ID: first.ID, Generation: first.Generation}},
	}))
	for _, test := range []struct{ id, plane, runner string }{
		{first.ID, plane, runner},
		{second.ID, updated, updated},
	} {
		record := checkAttempt(t, leases, test.id, measures.StateOpen)
		if record.ControlPlaneBuild != test.plane || record.RunnerBuild != test.runner {
			t.Fatalf("grant %s builds = %q, %q, want %q, %q", test.id, record.ControlPlaneBuild, record.RunnerBuild, test.plane, test.runner)
		}
	}
	builds, err := leases.store.RunnerBuilds(t.Context())
	if err != nil || len(builds) != 1 || builds[0].Name != "worker" || builds[0].Build != updated || !builds[0].Healthy {
		t.Fatalf("current runner observations = %+v, %v", builds, err)
	}

	fixes, err := ParseInstalledFixes(`[{"link":"https://example.org/fix","description":"Correction","runner":["` + updated + `"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", "(devel)", strings.Repeat("a", 64), "unknown"} {
		wantJob(t, leases, Job{Grant: Grant{WorkItem: "legacy-" + raw, Role: "author"}})
		grant := oneGrant(t, syncRunner(t, leases, "old", SyncReport{Build: raw}))
		record := checkAttempt(t, leases, grant.ID, measures.StateOpen)
		if record.RunnerBuild != buildidentity.Unknown || slices.Contains(fixes[0].Runner, record.RunnerBuild) {
			t.Fatalf("legacy runner %q identified as %q", raw, record.RunnerBuild)
		}
		builds, err := leases.store.RunnerBuilds(t.Context())
		if err != nil || !slices.ContainsFunc(builds, func(b RunnerBuild) bool {
			return b.Name == "old" && b.Build == buildidentity.Unknown
		}) {
			t.Fatalf("legacy runner observation = %+v, %v", builds, err)
		}
	}
	legacy, err := decodeAttempt([]byte(`{"id":"old","runner":"worker","role":"author"}`))
	if err != nil || legacy.ControlPlaneBuild != buildidentity.Unknown || legacy.RunnerBuild != buildidentity.Unknown {
		t.Fatalf("legacy attempt = %+v, %v", legacy, err)
	}
}
