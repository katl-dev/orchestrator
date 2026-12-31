package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

func workflowRoute(operation string) *roles.OperatorWorkflow {
	return &roles.OperatorWorkflow{
		Start:    "The CLI is installed and the worker is stopped.",
		Commands: "worker " + operation + " example",
		Progress: "The CLI confirms the request.",
		Errors:   "Correct an unknown worker name and retry.",
		End:      "The worker status reflects the request.",
	}
}

func (f *fixture) attachWorkflowFiler() {
	f.t.Helper()
	// Checkpointed drafts are read entirely from the store.
	filer, err := filing.New(f.store, new(github.Client), new(github.Cache), new(admission.Admitter), new(decisions.Decisions), filing.Config{})
	if err != nil {
		f.t.Fatal(err)
	}
	f.filer = filer
}

func (f *fixture) storeWorkflowDraft(source int, key string, matched bool, route *roles.OperatorWorkflow) {
	f.t.Helper()
	ctx := f.t.Context()
	id := controlplane.Key{Kind: controlplane.Filing, ID: strconv.Itoa(source)}
	row, err := f.store.Get(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	draft := map[string]any{"standing": issueNumber, "workflow": route}
	if matched {
		draft["match"] = issueNumber
	}
	data, err := json.Marshal(map[string]any{"drafts": map[string]any{key: draft}})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.Write(ctx, id, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            string(filing.Filed),
		Data:             data,
		Cause:            "filing checkpointed",
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) wantWorkflows(use workflowUse, revisions ...workflowRevision) {
	f.t.Helper()
	item := f.storedItem()
	if item.WorkflowUse != use || !slices.Equal(item.Workflows, revisions) {
		f.t.Fatalf("workflow revisions = %+v, use = %+v, want %+v, %+v",
			item.Workflows, item.WorkflowUse, revisions, use)
	}
}

func (f *fixture) finishWorkflowAnswer(g controlplane.LeaseGrant, route *roles.OperatorWorkflow) {
	f.t.Helper()
	var body string
	switch g.Role {
	case planner:
		f.uploadPlan(g, planText)
		body = rolestest.Planner(map[string]any{"workflow": route})
	case implementer:
		body = rolestest.Implementer(map[string]any{
			"status":     "workflow",
			"workflow":   route,
			"summary":    nil,
			"commit":     nil,
			"risks":      nil,
			"decisions":  nil,
			"follow_ups": nil,
		})
	case debugger:
		body = rolestest.Debugger(map[string]any{
			"status":    "workflow",
			"workflow":  route,
			"commit":    nil,
			"cause":     nil,
			"ruled_out": nil,
		})
	default:
		f.t.Fatalf("unexpected workflow role %q", g.Role)
	}
	f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: harnessResult(f.t, body)})
}

func (f *fixture) wantWorkflowSettlement(g controlplane.LeaseGrant, settlement measures.Settlement, outcome measures.Outcome) {
	f.t.Helper()
	a, err := f.store.Attempt(f.t.Context(), g.ID)
	if err != nil || a.State != measures.StateSettled || a.Settlement != settlement || a.Outcome != outcome {
		f.t.Fatalf("attempt state = %s/%s/%s, want settled/%s/%s (error %v)",
			a.State, a.Settlement, a.Outcome, settlement, outcome, err)
	}
}

// Rejects treating a matched workflow as the original or refreshing the seed
// on a later pass, including an initially empty seed.
func TestWorkItemWorkflowSeedsOriginalOnce(t *testing.T) {
	route := workflowRoute("start")
	for _, tc := range []struct {
		name     string
		original bool
		route    *roles.OperatorWorkflow
	}{
		{name: "original", original: true, route: route},
		{name: "original without a route", original: true},
		{name: "proposals only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.attachWorkflowFiler()
			var want []workflowRevision
			if tc.original {
				f.storeWorkflowDraft(21, "original", false, tc.route)
			}
			if tc.route != nil {
				want = []workflowRevision{{ID: "filing/21/original", Route: *tc.route}}
			}
			f.storeWorkflowDraft(22, "matching", true, workflowRoute("restart"))
			f.storeWorkflowDraft(23, "unrelated", true, workflowRoute("status"))
			f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
			f.pass()
			_, item := f.phase(WaitMaintainer)
			if !item.WorkflowSeeded {
				t.Fatal("the hold prevented workflow seeding")
			}
			f.wantWorkflows(workflowUse{}, want...)

			f.storeWorkflowDraft(21, "original", false, workflowRoute("stop"))
			f.restart()
			f.attachWorkflowFiler()
			f.pass()
			f.wantWorkflows(workflowUse{}, want...)
		})
	}
}

const (
	workflowInForceHeading  = "## Workflow in force\n\n"
	workflowProposalHeading = "## Matched workflow proposals\n\n"
)

// Reject eliding the route on direct work or a debugger escalation, treating
// a match as current, or offering a match again after planning is complete.
func TestWorkItemWorkflowBriefsScopingRoles(t *testing.T) {
	for _, role := range []string{planner, implementer, debugger} {
		t.Run(role, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.attachWorkflowFiler()
			original, proposal := workflowRoute("start"), workflowRoute("restart")
			f.storeWorkflowDraft(21, "original", false, original)
			f.storeWorkflowDraft(22, "matching", true, proposal)
			f.repo.liveLabels = map[string]github.Attribution{"interface": {}}
			if role != planner {
				f.repo.liveLabels[issues.NoPlanLabel] = github.Attribution{}
			}
			f.pass()
			generation := int64(1)
			if role == debugger {
				for range 2 {
					author := f.grant(implementer, generation)
					f.sync(controlplane.AttemptReport{
						ID:         author.ID,
						Generation: author.Generation,
						Result: &controlplane.AttemptResult{
							Outcome: measures.OutcomeFailed,
						},
					})
					f.pass()
					f.pass()
					generation++
				}
			}
			grant := f.grant(role, generation)
			current, suggestions, found := strings.Cut(grant.Brief, workflowProposalHeading)
			if !found || !strings.Contains(current, workflowInForceHeading+"Revision filing/21/original\n\n"+original.Markdown()) ||
				strings.Contains(current, proposal.Commands) || strings.Contains(suggestions, original.Commands) ||
				!strings.Contains(suggestions, "Proposal from filing on #22\n\n"+proposal.Markdown()) {
				t.Fatalf("brief does not separate the filed route and the matched proposal: %s", grant.Brief)
			}
			if c := grant.ResultContext; c == nil || !c.MarkConfigured || !c.Marked || !c.HasWorkflow {
				t.Fatalf("workflow facts in grant = %+v", c)
			}
			if role == planner {
				reportPlan(f, grant, planText)
				f.pass()
				f.pass()
				author := f.grant(implementer, generation+1)
				if !strings.Contains(author.Brief, workflowInForceHeading+"Revision filing/21/original\n\n"+original.Markdown()) ||
					strings.Contains(author.Brief, workflowProposalHeading) || strings.Contains(author.Brief, proposal.Commands) {
					t.Fatalf("planned author's brief = %s", author.Brief)
				}
			}
		})
	}
}

// A match alone must leave the route missing. Once adopted by a direct
// author, the same route appears exactly once, as the new revision.
func TestWorkItemWorkflowBriefOmitsAdoptedProposal(t *testing.T) {
	f := setup(t)
	f.attachWorkflowFiler()
	proposal := workflowRoute("restart")
	f.storeWorkflowDraft(22, "matching", true, proposal)
	f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
	f.pass()
	author := f.grant(implementer, 1)
	current, suggestions, found := strings.Cut(author.Brief, workflowProposalHeading)
	if c := author.ResultContext; c == nil || c.HasWorkflow || !found ||
		!strings.Contains(current, workflowInForceHeading+"No operator workflow is in force.") ||
		strings.Contains(current, proposal.Commands) || !strings.Contains(suggestions, proposal.Commands) {
		t.Fatalf("proposal-only grant = %+v", author)
	}
	f.finishWorkflowAnswer(author, proposal)
	f.pass()
	f.pass()
	next := f.grant(implementer, 2)
	if c := next.ResultContext; c == nil || !c.HasWorkflow ||
		!strings.Contains(next.Brief, workflowInForceHeading+"Revision attempt/"+author.ID+"\n\n"+proposal.Markdown()) ||
		strings.Contains(next.Brief, workflowProposalHeading) || strings.Count(next.Brief, proposal.Commands) != 1 {
		t.Fatalf("grant after adopting a proposal = %+v", next)
	}
}

// filedIssueMaterial reads issue text through the real admission boundary and
// admits every head.
type filedIssueMaterial struct {
	fakeMaterial
	admitter *admission.Admitter
}

func newFiledIssueMaterial(f *fixture, body string) filedIssueMaterial {
	f.t.Helper()
	f.repo.issueAuthor = github.Actor{ID: 7}
	f.repo.issueBody = body
	text, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	client := materialClientWithIssues(f.t, map[int]string{issueNumber: fmt.Sprintf(
		`{"number":%d,"state":"OPEN","title":"Issue title","body":%s,"issueFieldValues":{"nodes":[]},"author":{"__typename":"User","databaseId":7}}`,
		issueNumber, text,
	)})
	return filedIssueMaterial{
		fakeMaterial: true,
		admitter:     admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7}),
	}
}

func (m filedIssueMaterial) IssueMaterial(ctx context.Context, issue int, readyLabel string) (admission.Material, error) {
	return m.admitter.IssueMaterial(ctx, issue, readyLabel)
}

func (m filedIssueMaterial) IssueMaterialFromSnapshot(ctx context.Context, issue github.Issue, readyLabel string) (admission.Material, error) {
	return m.admitter.IssueMaterialFromSnapshot(ctx, issue, readyLabel)
}

// Reject letting accumulated matches grow a lease past the sync reply, which
// would leave the job advertised and never granted, or omitting them silently.
func TestWorkItemWorkflowBriefBoundsProposals(t *testing.T) {
	const matches = 70
	for _, role := range []string{planner, implementer} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			f.attachWorkflowFiler()
			if role == implementer {
				f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			}
			for i := range matches {
				route := workflowRoute(fmt.Sprintf("restart-%d", i))
				for _, text := range []*string{&route.Start, &route.Progress, &route.Errors, &route.End} {
					*text = strings.Repeat("x", 3700)
				}
				if err := route.Validate("task"); err != nil {
					t.Fatal(err)
				}
				f.storeWorkflowDraft(100+i, "matching", true, route)
			}
			f.pass()
			grant := f.grant(role, 1)
			shown := strings.Count(grant.Brief, "Proposal from filing on #")
			if !apiserver.LeaseFits(grant) || len(grant.Brief) > workflowProposalLimit+4096 ||
				shown == 0 || !strings.Contains(grant.Brief, "Proposal from filing on #169\n") ||
				!strings.Contains(grant.Brief, fmt.Sprintf("Matched proposals left out to bound this brief: %d.", matches-shown)) {
				t.Fatalf("brief of %d bytes shows %d of %d proposals", len(grant.Brief), shown, matches)
			}
		})
	}
}

// Reject budgeting proposals before adding the admitted PR conversation.
// A first plan after design rejection has to fit through the real sync reply.
func TestWorkItemWorkflowProposalsFitWithAdmittedPRConversation(t *testing.T) {
	for _, tc := range []struct {
		commentSize, shown int
	}{{60000, 1}, {62000, 0}} {
		t.Run(strconv.Itoa(tc.commentSize), func(t *testing.T) {
			f := setup(t)
			f.attachWorkflowFiler()
			f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead, Author: github.Actor{ID: botAccount}}}
			if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: 1, Head: deliveryHead, Verdict: review.Design}); err != nil {
				t.Fatal(err)
			}
			for i := range 4 {
				route := workflowRoute(fmt.Sprintf("restart-%d", i))
				for _, field := range []*string{&route.Start, &route.Progress, &route.Errors, &route.End} {
					*field = strings.Repeat("x", 3700)
				}
				if err := route.Validate("task"); err != nil {
					t.Fatal(err)
				}
				f.storeWorkflowDraft(100+i, "matching", true, route)
			}
			comment := strings.Repeat("P", tc.commentSize)
			client := materialClientWithConversation(t, nil, nil, slices.Repeat([]string{comment}, 16))
			f.repo.issueAuthor = github.Actor{ID: 7}
			f.material = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})
			f.pass()
			f.phase(ToPlan)
			server, err := apiserver.NewServer("maintainer-token", map[string]string{"worker": "runner-token"},
				func() (*controlplane.Store, error) { return f.store, nil }, func() *controlplane.Leases { return f.leases })
			if err != nil {
				t.Fatal(err)
			}
			api := apiv1.NewAPIClient(apitest.Connect(t, server))
			ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer runner-token")
			reply, err := api.Sync(ctx, &apiv1.SyncRequest{Labels: []string{"fixture"}, FreeSlots: map[string]int32{"agent": 1}})
			if err != nil || len(reply.GetGranted()) != 1 || reply.GetGranted()[0].GetRole() != planner {
				t.Fatalf("sync granted %d leases, want one Planner lease, error = %v", len(reply.GetGranted()), err)
			}
			brief := reply.GetGranted()[0].GetBrief()
			if comments, proposals := strings.Count(brief, comment), strings.Count(brief, "Proposal from filing on #"); comments != 16 || proposals != tc.shown {
				t.Fatalf("brief has %d PR comments and %d proposals, want 16 comments and %d proposals", comments, proposals, tc.shown)
			}
		})
	}
}

// Reject applying a correction to the fresh brief only or offering a match
// to an author fixing an open pull request on a direct task.
func TestWorkItemWorkflowBriefRefreshesResumedFix(t *testing.T) {
	f := setup(t, ciConfig)
	f.attachWorkflowFiler()
	original, corrected, proposal := workflowRoute("start"), workflowRoute("enable"), workflowRoute("restart")
	f.storeWorkflowDraft(21, "original", false, original)
	f.storeWorkflowDraft(22, "matching", true, proposal)
	f.material = newFiledIssueMaterial(f, original.Markdown()+"Keep the worker enabled.")
	f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead, Author: github.Actor{ID: botAccount}}}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.pass()
	f.phase(ToFix)
	author := f.grant(implementer, 1)
	if !strings.Contains(author.Brief, workflowInForceHeading+"Revision filing/21/original\n\n"+original.Markdown()) ||
		strings.Count(author.Brief, original.Commands) != 1 || !strings.Contains(author.Brief, "Keep the worker enabled.") ||
		strings.Contains(author.Brief, workflowProposalHeading) || strings.Contains(author.Brief, proposal.Commands) {
		t.Fatalf("first fix brief = %s", author.Brief)
	}
	const session = "holder-session"
	result := rolestest.Implementer(map[string]any{
		"status":     "workflow",
		"workflow":   corrected,
		"summary":    nil,
		"commit":     nil,
		"risks":      nil,
		"decisions":  nil,
		"follow_ups": nil,
	})
	f.sync(controlplane.AttemptReport{ID: author.ID, Generation: author.Generation, Result: harnessResult(t, result, session)})
	f.pass()
	f.pass()
	fix := f.grant(implementer, 2)
	if fix.Resume != session {
		t.Fatalf("fix session = %q, want %q", fix.Resume, session)
	}
	if !strings.Contains(fix.Brief, "Keep the worker enabled.") {
		t.Fatalf("fix brief lost the issue text after the filed route: %s", fix.Brief)
	}
	for _, brief := range []string{fix.Brief, fix.ResumeBrief} {
		if !strings.Contains(brief, workflowInForceHeading+"Revision attempt/"+author.ID+"\n\n"+corrected.Markdown()) ||
			strings.Contains(brief, "filing/21/original") || strings.Contains(brief, original.Commands) ||
			strings.Contains(brief, workflowProposalHeading) || strings.Contains(brief, proposal.Commands) {
			t.Fatalf("fix brief after correction = %s", brief)
		}
	}
}

// Reject giving identical guidance for an absent and a configured mark
// mapping, or giving the runner different facts from the ones in the brief.
func TestWorkItemWorkflowBriefMatchesPlannerValidation(t *testing.T) {
	template, err := roles.Load(planner)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, statement, suppliedProblem, nullProblem string
		configured, marked, hasWorkflow               bool
	}{
		{
			name:        "route in force",
			configured:  true,
			marked:      true,
			hasWorkflow: true,
			statement:   "Return null `workflow` to keep the route in force. To correct it, supply a complete replacement.",
		},
		{
			name:        "marked without route",
			configured:  true,
			marked:      true,
			nullProblem: "workflow",
			statement:   "Supply a non-null `workflow`. A null `workflow` is refused for marked work without a route.",
		},
		{
			name:            "unmarked with mapping",
			configured:      true,
			suppliedProblem: "journey",
			statement:       "Return null `workflow` if no operator route changes. If you supply a `workflow`, include a non-null `journey` in the same result.",
		},
		{
			name:      "unmarked without mapping",
			statement: "You may supply a `workflow` without a `journey`.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var config string
			if tc.configured {
				config = journeyLabels
			}
			f := setup(t, config)
			if tc.marked {
				f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
			}
			if tc.hasWorkflow {
				f.attachWorkflowFiler()
				f.storeWorkflowDraft(21, "original", false, workflowRoute("start"))
			}
			f.pass()
			grant := f.grant(planner, 1)
			c := grant.ResultContext
			if c == nil || c.RequestKind != "plan" || c.MarkConfigured != tc.configured || c.Marked != tc.marked || c.HasWorkflow != tc.hasWorkflow {
				t.Fatalf("planner facts = %+v", c)
			}
			if !strings.Contains(grant.Brief, tc.statement) ||
				tc.suppliedProblem == "journey" && strings.Contains(grant.Brief, "No journey is required.") {
				t.Fatalf("planner brief = %s, want %q", grant.Brief, tc.statement)
			}
			ctx := roles.Context{RequestKind: c.RequestKind, MarkConfigured: c.MarkConfigured, Marked: c.Marked, HasWorkflow: c.HasWorkflow}
			for _, result := range []struct {
				workflow *roles.OperatorWorkflow
				problem  string
			}{
				{workflowRoute("restart"), tc.suppliedProblem},
				{nil, tc.nullProblem},
			} {
				body := harnessResult(t, rolestest.Planner(map[string]any{"workflow": result.workflow})).Body
				err := template.Validate(body, ctx)
				if result.problem == "" {
					if err != nil {
						t.Errorf("expected plan to pass validation: %v", err)
					}
					continue
				}
				var invalid *roles.Invalid
				if !errors.As(err, &invalid) || len(invalid.Problems) != 1 || invalid.Problems[0].Path != result.problem {
					t.Errorf("plan validation = %v, want a refusal on %s", err, result.problem)
				}
			}
		})
	}
}

// A spec-only request needs the current route without reopening its scope.
func TestWorkItemWorkflowBriefForJourneyRequest(t *testing.T) {
	f := setup(t, journeyLabels)
	f.attachWorkflowFiler()
	original, proposal := workflowRoute("start"), workflowRoute("restart")
	f.storeWorkflowDraft(21, "original", false, original)
	f.storeWorkflowDraft(22, "matching", true, proposal)
	f.markedHead(false)
	f.pass()
	grant := f.grant(planner, 1)
	if c := grant.ResultContext; c == nil || c.RequestKind != "journey" || !c.MarkConfigured || !c.Marked || !c.HasWorkflow {
		t.Fatalf("journey request facts = %+v", c)
	}
	if !strings.Contains(grant.Brief, workflowInForceHeading+"Revision filing/21/original\n\n"+original.Markdown()) ||
		!strings.Contains(grant.Brief, "Return status journey") || strings.Contains(grant.Brief, "## Plan workflow requirements") ||
		strings.Contains(grant.Brief, workflowProposalHeading) || strings.Contains(grant.Brief, proposal.Commands) {
		t.Fatalf("journey request brief = %s", grant.Brief)
	}
}

// Proposal lookup failures must withdraw stale demand, and a withheld issue
// must never enter the proposal lookup after its original route was seeded.
func TestWorkItemWorkflowBriefRetriesProposalRead(t *testing.T) {
	f := setup(t)
	f.attachWorkflowFiler()
	f.storeWorkflowDraft(21, "original", false, workflowRoute("start"))
	proposal := workflowRoute("restart")
	f.storeWorkflowDraft(22, "matching", true, proposal)
	f.pass()
	filer := f.filer
	unavailable := errors.New("workflow proposals unavailable")
	f.filer = failedWorkflowRead{draftFiler: filer, err: unavailable}
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, unavailable) {
		t.Fatalf("proposal read error = %v, want %v", err, unavailable)
	}
	f.noGrant()
	f.material = fakeMaterial(false)
	f.pass()
	f.noGrant()
	f.material = fakeMaterial(true)
	f.filer = filer
	f.pass()
	grant := f.grant(planner, 1)
	if !strings.Contains(grant.Brief, proposal.Markdown()) {
		t.Fatalf("brief after proposal read recovered = %s", grant.Brief)
	}
}

// A failed filing read must leave the item unseeded and withdraw even demand
// left by an earlier pass, so no answer can settle against a partial seed.
func TestWorkItemWorkflowRetriesSeedRead(t *testing.T) {
	f := setup(t)
	f.pass()
	f.attachWorkflowFiler()
	route := workflowRoute("start")
	f.storeWorkflowDraft(21, "original", false, route)
	filer := f.filer
	unavailable := errors.New("pending filing is not yet visible")
	f.filer = failedWorkflowRead{draftFiler: filer, err: unavailable}
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, unavailable) {
		t.Fatalf("seed pass error = %v, want %v", err, unavailable)
	}
	if f.storedItem().WorkflowSeeded {
		t.Fatal("failed filing read was marked complete")
	}
	f.wantWorkflows(workflowUse{})
	f.noGrant()

	f.filer = filer
	f.pass()
	f.wantWorkflows(workflowUse{}, workflowRevision{ID: "filing/21/original", Route: *route})
	f.grant(planner, 1)
}

type failedWorkflowRead struct {
	draftFiler
	err error
}

func (f failedWorkflowRead) Workflows(context.Context, int) (filing.IssueWorkflows, error) {
	return filing.IssueWorkflows{}, f.err
}

// A Planner may adopt a proposal by returning its route. The proposal key
// itself never becomes a revision, and a null answer keeps the filing source.
func TestWorkItemWorkflowRecordsPlannerJudgment(t *testing.T) {
	original, proposed := workflowRoute("start"), workflowRoute("restart")
	for _, tc := range []struct {
		name   string
		answer *roles.OperatorWorkflow
	}{
		{name: "keeps the original"},
		{name: "adopts the applicable proposal", answer: proposed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.attachWorkflowFiler()
			f.storeWorkflowDraft(21, "original", false, original)
			f.storeWorkflowDraft(22, "matching", true, proposed)
			f.storeWorkflowDraft(23, "unrelated", true, workflowRoute("status"))
			f.pass()
			g := f.grant(planner, 1)
			want := []workflowRevision{{ID: "filing/21/original", Route: *original}}
			f.wantWorkflows(workflowUse{}, want...)
			f.finishWorkflowAnswer(g, tc.answer)
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
			use := workflowUse{Generation: 1, PlanGeneration: 1, Head: g.StartHead}
			if tc.answer != nil {
				want = append(want, workflowRevision{
					ID:             "attempt/" + g.ID,
					Route:          *proposed,
					Generation:     1,
					PlanGeneration: 1,
					Head:           g.StartHead,
				})
			}
			f.wantWorkflows(use, want...)
			plans := f.storedItem().Plans
			if len(plans) != 1 || plans[0].WorkflowRevision != want[len(want)-1].ID ||
				plans[0].WorkflowBase != g.StartHead || plans[0].Head != "" || plans[0].Workflow != nil {
				t.Fatalf("stored plan = %+v, want binding to revision %q and granted base %s", plans, want[len(want)-1].ID, g.StartHead)
			}
		})
	}
}

// Rejects losing historical revisions, minting a revision for equal fields,
// and reusing a historical source when an older route comes back into force.
func TestRecordPlanWorkflowRevisionHistory(t *testing.T) {
	f := setup(t)
	first, changed := workflowRoute("start"), workflowRoute("restart")
	initial := Plan{Attempt: "first", Generation: 1, WorkflowBase: defaultHead, Workflow: first}
	plans := []Plan{
		initial,
		{Attempt: "changed", Generation: 2, WorkflowBase: "base-2", Workflow: changed},
		{Attempt: "equal", Generation: 3, WorkflowBase: "base-3", Workflow: workflowRoute("restart")},
		{Attempt: "null", Generation: 4, WorkflowBase: "base-4"},
		{Attempt: "restored", Generation: 5, WorkflowBase: "base-5", Workflow: first},
	}
	bindings := []string{"attempt/first", "attempt/changed", "attempt/changed", "attempt/changed", "attempt/restored"}
	var revisions []workflowRevision
	for i, plan := range plans {
		if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
			t.Fatal(err)
		}
		item := f.storedItem()
		if len(item.Plans) != i+1 || item.Plans[i].WorkflowRevision != bindings[i] ||
			item.Plans[i].WorkflowBase != plan.WorkflowBase || item.Plans[i].Workflow != nil {
			t.Fatalf("plan %d did not keep its revision and base: %+v", plan.Generation, item.Plans)
		}
		if i == 0 || bindings[i] != bindings[i-1] {
			revisions = append(revisions, workflowRevision{
				ID:             bindings[i],
				Route:          *plan.Workflow,
				Generation:     plan.Generation,
				PlanGeneration: plan.Generation,
				Head:           plan.WorkflowBase,
			})
		}
		f.wantWorkflows(workflowUse{
			Generation:     plan.Generation,
			PlanGeneration: plan.Generation,
			Head:           plan.WorkflowBase,
		}, revisions...)
	}

	before := f.storedItem()
	if err := RecordPlan(t.Context(), f.store, issueNumber, initial); err != nil {
		t.Fatal(err)
	}
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 6, Workflow: changed}); err == nil {
		t.Fatal("accepted a workflow with no source attempt")
	}
	if after := f.storedItem(); !reflect.DeepEqual(before, after) {
		t.Fatalf("replay or invalid replacement changed the item: before %+v, after %+v", before, after)
	}
}

// Rejects sending an author discovery through push publication or rejecting
// it for an old round-one report. Equal answers advance the use only.
func TestWorkItemWorkflowRecordsAuthorAnswers(t *testing.T) {
	for _, role := range []string{implementer, debugger} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			f.planFirst()
			route := workflowRoute("start")
			var revision workflowRevision
			generation := int64(2)
			for range 2 {
				if role == debugger {
					for range 2 {
						g := f.grant(implementer, generation)
						f.sync(controlplane.AttemptReport{
							ID:         g.ID,
							Generation: g.Generation,
							Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
						})
						f.pass()
						f.pass()
						generation++
					}
				}
				g := f.grant(role, generation)
				if round, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1,
					map[string][]byte{"report.md": []byte("Earlier failed check.")}); err != nil || round != 1 {
					t.Fatalf("report upload through round %d, error %v", round, err)
				}
				// A hold stops grants but does not put an ended answer aside.
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
				f.finishWorkflowAnswer(g, route)
				f.pass()
				f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
				if revision.ID == "" {
					revision = workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: generation, PlanGeneration: 1, Head: g.StartHead}
				}
				f.wantWorkflows(workflowUse{Generation: generation, PlanGeneration: 1, Head: g.StartHead}, revision)
				f.repo.liveLabels = nil
				f.pass()
				generation++
			}
			if f.repo.prCreates != 0 || len(f.repo.comments) != 1 {
				t.Fatalf("discoveries published a PR or added comments: %d PRs, %d comments", f.repo.prCreates, len(f.repo.comments))
			}
		})
	}
}

// A manual close while the attempt is out invalidates its answer even if the
// issue is still admitted and the cache has not observed the closure.
func TestWorkItemWorkflowRejectsClosedIssue(t *testing.T) {
	for _, role := range []string{planner, implementer} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cached-open=%t", role, cached), func(t *testing.T) {
				f := setup(t)
				f.attachWorkflowFiler()
				f.storeWorkflowDraft(21, "original", false, workflowRoute("start"))
				generation := int64(1)
				if role == implementer {
					f.planFirst()
					generation++
				} else {
					f.pass()
				}
				g := f.grant(role, generation)
				before := f.storedItem()
				comments := len(f.repo.comments)
				f.repo.state = "CLOSED"
				if cached {
					f.repo.cachedState = "OPEN"
				}
				f.finishWorkflowAnswer(g, workflowRoute("restart"))
				f.pass()
				f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
				f.repo.state, f.repo.cachedState = "OPEN", ""
				f.pass()
				f.wantWorkflows(before.WorkflowUse, before.Workflows...)
				if plans := f.storedItem().Plans; !reflect.DeepEqual(plans, before.Plans) || len(f.repo.comments) != comments {
					t.Fatalf("closed issue accepted a plan: %+v, comments = %d, want %d", plans, len(f.repo.comments), comments)
				}
			})
		}
	}
}

// Withdrawal supersedes the plan even when it keeps the current route. A
// check gated on a non-null workflow would also publish a stale plan comment.
func TestWorkItemWorkflowRejectsNullPlanAfterWithdrawal(t *testing.T) {
	f := setup(t)
	f.attachWorkflowFiler()
	route := workflowRoute("start")
	f.storeWorkflowDraft(21, "original", false, route)
	f.pass()
	g := f.grant(planner, 1)
	f.material = fakeMaterial(false)
	f.finishWorkflowAnswer(g, nil)
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
	f.wantWorkflows(workflowUse{}, workflowRevision{ID: "filing/21/original", Route: *route})
	if plans := f.storedItem().Plans; len(plans) != 0 || len(f.repo.comments) != 0 {
		t.Fatalf("withdrawn plan recorded or published: %+v, %d comments", plans, len(f.repo.comments))
	}
}

// A newer plan supersedes the outstanding Planner even if the newer plan
// has no route. Comparing only workflow generations would accept the stale plan.
func TestWorkItemWorkflowRejectsSupersededPlan(t *testing.T) {
	f := setup(t)
	f.pass()
	g := f.grant(planner, 1)
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 2, Text: planText}); err != nil {
		t.Fatal(err)
	}
	f.finishWorkflowAnswer(g, workflowRoute("start"))
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
	f.wantWorkflows(workflowUse{})
	if plans := f.storedItem().Plans; len(plans) != 1 || plans[0].Generation != 2 {
		t.Fatalf("superseded result recorded a plan: %+v", plans)
	}
}

type workflowAdmission struct {
	materialSource
	read func() error
}

func (m workflowAdmission) IssueMaterial(ctx context.Context, issue int, readyLabel string) (admission.Material, error) {
	if err := m.read(); err != nil {
		return admission.Material{}, err
	}
	return m.materialSource.IssueMaterial(ctx, issue, readyLabel)
}

// A plan committed during the live reads must survive the older answer's
// write. The retry then judges the old answer against the stored new cycle.
func TestWorkItemWorkflowFencesConcurrentPlanWrite(t *testing.T) {
	f := setup(t)
	f.pass()
	g := f.grant(planner, 1)
	f.finishWorkflowAnswer(g, workflowRoute("start"))
	material := f.material
	newer := Plan{Generation: 2, Attempt: "newer", Text: planText, Workflow: workflowRoute("restart"), WorkflowBase: "newer-base"}
	f.material = workflowAdmission{
		materialSource: material,
		read: func() error {
			return RecordPlan(t.Context(), f.store, issueNumber, newer)
		},
	}
	f.pass()
	f.deliveryState(g.ID, measures.StateEnded, measures.OutcomeDone)
	f.material = material
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
	f.wantWorkflows(workflowUse{Generation: 2, PlanGeneration: 2, Head: newer.WorkflowBase},
		workflowRevision{ID: "attempt/newer", Route: *newer.Workflow, Generation: 2, PlanGeneration: 2, Head: newer.WorkflowBase})
	if plans := f.storedItem().Plans; len(plans) != 1 || plans[0].Attempt != newer.Attempt {
		t.Fatalf("older answer overwrote the concurrently recorded plan: %+v", plans)
	}
}

// A failed admission read is retryable and cannot be taken as either
// permission to record the result or a decision to discard it.
func TestWorkItemWorkflowRetriesSettlementRead(t *testing.T) {
	f := setup(t)
	f.pass()
	g := f.grant(planner, 1)
	route := workflowRoute("start")
	f.finishWorkflowAnswer(g, route)
	material := f.material
	unavailable := errors.New("issue material is unavailable")
	f.material = workflowAdmission{materialSource: material, read: func() error { return unavailable }}
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, unavailable) {
		t.Fatalf("settlement error = %v, want %v", err, unavailable)
	}
	f.deliveryState(g.ID, measures.StateEnded, measures.OutcomeDone)
	f.wantWorkflows(workflowUse{})
	if plans := f.storedItem().Plans; len(plans) != 0 {
		t.Fatalf("failed admission read recorded a plan: %+v", plans)
	}
	f.material = material
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
	f.wantWorkflows(workflowUse{Generation: 1, PlanGeneration: 1, Head: g.StartHead},
		workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: 1, PlanGeneration: 1, Head: g.StartHead})
}

// An author given a PR head cannot cover a different head or fall back to
// a default-based grant when that PR closes.
func TestWorkItemWorkflowRejectsStaleAuthorHead(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("pr-closed=%t", closed), func(t *testing.T) {
			f := setup(t)
			f.planFirst()
			f.repo.prs = []github.PR{{Number: 42, HeadOID: deliveryHead, State: "OPEN", Author: github.Actor{ID: botAccount}}}
			if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: 1, Head: deliveryHead, Verdict: review.Changes, Risky: true}); err != nil {
				t.Fatal(err)
			}
			f.pass()
			g := f.grant(implementer, 2)
			if g.StartHead != deliveryHead {
				t.Fatalf("author granted %q, want PR head %q", g.StartHead, deliveryHead)
			}
			before := f.storedItem()
			if closed {
				f.repo.prs[0].State = "CLOSED"
			} else {
				f.repo.prs[0].HeadOID = "moved-pr-head"
			}
			f.finishWorkflowAnswer(g, workflowRoute("start"))
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
			f.wantWorkflows(before.WorkflowUse, before.Workflows...)
			if plans := f.storedItem().Plans; !reflect.DeepEqual(plans, before.Plans) {
				t.Fatalf("stale author changed plans: %+v", plans)
			}
		})
	}
}

// An expired writer can report a valid discovery but its lease cannot
// authorize a workflow mutation.
func TestWorkItemWorkflowIgnoresFencedAuthor(t *testing.T) {
	f := setup(t)
	f.planFirst()
	g := f.grant(implementer, 2)
	before := f.storedItem()
	f.now = f.now.Add(g.TimeLeft + time.Second)
	f.finishWorkflowAnswer(g, workflowRoute("start"))
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementFenced, measures.OutcomeDone)
	f.wantWorkflows(before.WorkflowUse, before.Workflows...)
	if plans := f.storedItem().Plans; !reflect.DeepEqual(plans, before.Plans) {
		t.Fatalf("fenced author changed plans: %+v", plans)
	}
}

// Advancing the default branch preserves the granted base of a valid answer.
func TestWorkItemWorkflowKeepsGrantedDefaultHead(t *testing.T) {
	for _, role := range []string{planner, implementer} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			generation := int64(1)
			if role == implementer {
				f.planFirst()
				generation++
			} else {
				f.pass()
			}
			g := f.grant(role, generation)
			if err := f.store.RecordTarget([]byte(fixtureTarget), "moved-default-head"); err != nil {
				t.Fatal(err)
			}
			route := workflowRoute("start")
			f.finishWorkflowAnswer(g, route)
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
			f.wantWorkflows(workflowUse{Generation: generation, PlanGeneration: 1, Head: g.StartHead},
				workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: generation, PlanGeneration: 1, Head: g.StartHead})
		})
	}
}

// A crash between the WorkItem write and attempt settlement must preserve
// the accepted decision even if a live or cached read now sees a closed issue.
func TestWorkItemWorkflowReplaysAcceptedAnswerAfterClosure(t *testing.T) {
	for _, role := range []string{planner, implementer} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			generation := int64(1)
			if role == implementer {
				f.planFirst()
				generation++
			} else {
				f.pass()
			}
			g := f.grant(role, generation)
			route := workflowRoute("start")
			f.finishWorkflowAnswer(g, route)
			f.deliveryState(g.ID, measures.StateEnded, measures.OutcomeDone)
			a, err := f.store.Attempt(t.Context(), g.ID)
			if err != nil {
				t.Fatal(err)
			}
			if role == planner {
				plan, err := f.readPlan(t.Context(), a)
				if err != nil {
					t.Fatal(err)
				}
				if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
					t.Fatal(err)
				}
			} else if err := f.recordWorkflowAnswer(t.Context(), issueNumber, Facts{}, a); err != nil {
				t.Fatal(err)
			}
			f.restart()
			f.repo.state = "CLOSED"
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
			f.wantWorkflows(workflowUse{Generation: generation, PlanGeneration: 1, Head: g.StartHead},
				workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: generation, PlanGeneration: 1, Head: g.StartHead})
			if plans := f.storedItem().Plans; len(plans) != 1 {
				t.Fatalf("recorded plan replay advanced history: %+v", plans)
			}
		})
	}
}
