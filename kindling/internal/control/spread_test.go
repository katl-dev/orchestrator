package control

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func spreadFixture(t *testing.T, h *scriptedReviewer, tests bool, minAdded int) (*fixture, string, map[string]string) {
	t.Helper()
	f := newFiling(t)
	f.fakeDelivery(h)
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{
			Code:     []string{"**/*.go"},
			Tests:    []string{"**/*_test.go"},
			MinAdded: minAdded,
			Marker:   "Deliberate duplication:",
		}
		c.Roles = map[string]config.RoleSpec{
			config.RoleScout:        {Profiles: []string{"two/c/low"}},
			config.RoleArchitecture: {Profiles: []string{"two/c/low"}},
		}
		c.Models = map[string]config.Model{"two/c": {ID: "review", Family: "independent"}}
	})
	old, changed := map[string]string{}, map[string]string{}
	for _, name := range []string{"a", "b", "c", "d"} {
		if tests {
			name += "_test"
		}
		old[name+".go"] = "package fixture\n\nvar " + name + " = resolveOld()\n"
		changed[name+".go"] = strings.ReplaceAll(old[name+".go"], "resolveOld", "resolveNew")
	}
	old["existing.go"] = "package fixture\n\nvar existing = resolveNew()\n"
	f.repo.Commit("main", old, "old callers")
	const branch = "kindling/issue-7"
	head := f.repo.Commit(branch, changed, "rename callers")
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.Head.Ref = branch
		st.PR.Base.Ref = "main"
	})
	f.record(decidetest.Implemented(head, 0))
	return f, head, old
}

func spreadObserve(t *testing.T, f *fixture) observe.Observation {
	t.Helper()
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	return o
}
