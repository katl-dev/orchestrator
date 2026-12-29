package release

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
)

const (
	TestMaintainer = maintainer
	TestMilestone  = milestoneTitle
)

func NewPlannerFixture(t *testing.T, size int, limits string) *PlannerFixture {
	t.Helper()
	f, rec := setupPlanning(t, size, limits)
	return &PlannerFixture{fixture: f, size: size, limits: limits, ReleaseIssue: int(rec.Issue.ObjectID), Key: controlplane.Key{Kind: controlplane.Release, ID: rec.Key}}
}

type PlannerFixture struct {
	*fixture
	size         int
	limits       string
	ReleaseIssue int
	Key          controlplane.Key
}

func (f *PlannerFixture) API() *githubtest.Server      { return f.api }
func (f *PlannerFixture) Store() *controlplane.Store   { return f.store }
func (f *PlannerFixture) Leases() *controlplane.Leases { return f.leases }
func (f *PlannerFixture) Record(p Phase) *Record       { return f.release(p) }
func (f *PlannerFixture) Resync()                      { f.resync() }
func (f *PlannerFixture) InvalidateIssue(n int)        { f.cache.InvalidateIssue(n) }
func (f *PlannerFixture) Advance(d time.Duration)      { f.advance(d) }
func (f *PlannerFixture) Now() time.Time               { return f.now() }
func (f *PlannerFixture) Hold(actor int)               { f.label(f.ReleaseIssue, actor) }
func (f *PlannerFixture) Issue(n int) *githubtest.TestIssue {
	return f.issue(n)
}

func (f *PlannerFixture) AddCandidate(n, milestone int, priority string) {
	f.addCandidate(n, milestone, priority)
}

func (f *PlannerFixture) Pass() (time.Duration, error) {
	return f.reconcile(f.t.Context(), f.Key)
}

type TestPlanFiler = planFiler

func (f *PlannerFixture) SetFiler(makeFiler func(*controlplane.Store, *github.Client, *github.Cache, *admission.Admitter, *decisions.Decisions) TestPlanFiler) {
	f.filer = makeFiler(f.store, f.client, f.cache, f.admitter, f.holds)
}

func (f *PlannerFixture) Restart() {
	f.t.Helper()
	if err := f.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.openStore()
	f.config(f.size, f.limits)
	f.resync()
}

func (f *PlannerFixture) Placement(n int, action string, actor int, at time.Time) {
	event := github.IssueEvent{Event: action, CreatedAt: at}
	event.Actor.ID = int64(actor)
	event.Milestone.Title = TestMilestone
	f.api.IssueEvents[n] = append(f.api.IssueEvents[n], event)
}

func (f *PlannerFixture) Comment(id int64, actor int, body string) {
	f.api.Comments[f.ReleaseIssue] = append(f.api.Comments[f.ReleaseIssue], githubtest.TestComment{ID: id, AuthorID: actor, Body: body})
}

func (f *PlannerFixture) SetLegacyPlan(plan []int) {
	f.t.Helper()
	row, err := read(f.t.Context(), f.store, f.Key)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.recordPlan(f.t.Context(), &row, plan, nil); err != nil {
		f.t.Fatal(err)
	}
}
