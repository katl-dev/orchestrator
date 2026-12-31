package scope

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
)

// Share fixtures with the external test that exercises Scope and WorkItem
// together, since WorkItem depends on Scope for its order entries.
const (
	TestRepository    = repository
	TestControlNumber = controlNumber
	TestMaintainerID  = maintainerID
	TestAppID         = appID
)

var (
	RecordedStore  = recordedStore
	CompleteFields = completeFields
	WorkItem       = workItem
)

func NewTestPass(t *testing.T, store *controlplane.Store, source issueSource, admitter *admission.Admitter, client *github.Client) func() {
	r := reconciler{store: store, source: source, admitter: admitter, github: client, branch: workitem.Branch, now: func() time.Time { return testNow }}
	return func() { pass(t, r) }
}
