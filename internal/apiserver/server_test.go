package apiserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

func testClient(t *testing.T, server *grpc.Server) apiv1.APIClient {
	t.Helper()
	return apiv1.NewAPIClient(apitest.Connect(t, server))
}

func TestPing(t *testing.T) {
	var held atomic.Bool
	server, err := apiserver.NewServer("maintainer-token", map[string]string{
		"workstation": "workstation-token",
		"laptop":      "laptop-token",
	}, func() (*controlplane.Store, error) {
		if held.Load() {
			return nil, errors.New("store is missing")
		}
		return nil, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := apitest.Connect(t, server)
	client := apiv1.NewAPIClient(conn)

	for _, tc := range []struct {
		name       string
		headers    []string
		wantCode   codes.Code
		wantRunner string
	}{
		{name: "maintainer", headers: []string{"Bearer maintainer-token"}},
		{name: "workstation", headers: []string{"Bearer workstation-token"}, wantRunner: "workstation"},
		{name: "laptop", headers: []string{"bearer laptop-token"}, wantRunner: "laptop"},
		{name: "unknown token", headers: []string{"Bearer wrong-token"}, wantCode: codes.Unauthenticated},
		{name: "wrong scheme", headers: []string{"Basic maintainer-token"}, wantCode: codes.Unauthenticated},
		{name: "missing header", wantCode: codes.Unauthenticated},
		{name: "multiple headers", headers: []string{"Bearer maintainer-token", "Bearer laptop-token"}, wantCode: codes.Unauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ctx = metadata.NewOutgoingContext(ctx, metadata.MD{"authorization": tc.headers})

			response, err := client.Ping(ctx, &apiv1.PingRequest{})
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("Ping status = %s, want %s (error %v)", code, tc.wantCode, err)
			}
			if tc.wantCode == codes.OK && response.GetRunnerName() != tc.wantRunner {
				t.Errorf("Ping runner = %q, want %q", response.GetRunnerName(), tc.wantRunner)
			}
		})
	}

	// A runner with valid credentials can Ping but cannot use any maintainer RPC.
	for _, tc := range []struct {
		method string
		req    proto.Message
	}{
		{apiv1.API_ListDecisions_FullMethodName, &apiv1.ListDecisionsRequest{}},
		{apiv1.API_GetDecision_FullMethodName, &apiv1.GetDecisionRequest{}},
		{apiv1.API_AnswerDecision_FullMethodName, &apiv1.AnswerDecisionRequest{}},
		{apiv1.API_RecordChoice_FullMethodName, &apiv1.RecordChoiceRequest{}},
		{apiv1.API_ListApprovals_FullMethodName, &apiv1.ListApprovalsRequest{}},
		{apiv1.API_GetApproval_FullMethodName, &apiv1.GetApprovalRequest{}},
		{apiv1.API_ListAttempts_FullMethodName, &apiv1.ListAttemptsRequest{}},
		{apiv1.API_GetAttempt_FullMethodName, &apiv1.GetAttemptRequest{}},
		{apiv1.API_ListEvents_FullMethodName, &apiv1.ListEventsRequest{}},
		{apiv1.API_ListWorkItems_FullMethodName, &apiv1.ListWorkItemsRequest{}},
		{apiv1.API_GetReleaseInWork_FullMethodName, &apiv1.GetReleaseInWorkRequest{}},
		{apiv1.API_GetWorkOrder_FullMethodName, &apiv1.GetWorkOrderRequest{}},
		{apiv1.API_GetBudgetPacing_FullMethodName, &apiv1.GetBudgetPacingRequest{}},
		{apiv1.API_GetBudgetFigures_FullMethodName, &apiv1.GetBudgetFiguresRequest{}},
		{apiv1.API_ResetCounters_FullMethodName, &apiv1.ResetCountersRequest{Number: 123, Key: "reset-1"}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := conn.Invoke(ctx, tc.method, tc.req, &apiv1.PingResponse{}); status.Code(err) != codes.Unauthenticated {
				t.Errorf("tokenless call = %v, want Unauthenticated", err)
			}
			runner := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer workstation-token")
			if err := conn.Invoke(runner, tc.method, tc.req, &apiv1.PingResponse{}); status.Code(err) != codes.PermissionDenied {
				t.Errorf("runner call = %v, want PermissionDenied", err)
			}
		})
	}

	t.Run("oversized request", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer maintainer-token")

		// A valid unknown field lets the empty Ping request exceed 1 MiB on the wire.
		request := &apiv1.PingRequest{}
		tag := protowire.AppendTag(nil, 2, protowire.BytesType)
		request.ProtoReflect().SetUnknown(protowire.AppendBytes(tag, make([]byte, 1<<20)))
		_, err := client.Ping(ctx, request)
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("oversized Ping error = %v, want ResourceExhausted", err)
		}
	})

	// An authenticated caller needs the reason, but checking readiness
	// before authentication would reveal it to a tokenless caller.
	t.Run("held store", func(t *testing.T) {
		held.Store(true)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer maintainer-token")
		if _, err := client.Ping(auth, &apiv1.PingRequest{}); status.Code(err) != codes.Unavailable ||
			!strings.Contains(status.Convert(err).Message(), "store not in use: store is missing") {
			t.Fatalf("authenticated Ping = %v, want Unavailable naming the missing store", err)
		}
		if _, err := client.Ping(ctx, &apiv1.PingRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("tokenless Ping = %v, want Unauthenticated", err)
		}
	})
}

// Filtering done items after limiting a page can leave the caller with no
// cursor to reach open issues beyond a run of done items.
func TestListWorkItemsPagesAcrossDoneItems(t *testing.T) {
	store := testSyncStore(t)
	for _, issue := range []int{101, 10, 9, 100, 11} {
		phase := "to-plan"
		if issue == 10 || issue == 11 {
			phase = controlplane.WorkItemDone
		}
		if _, err := store.Write(t.Context(), controlplane.IssueKey(issue), controlplane.Change{
			Phase: phase,
			Cause: "seed WorkItem",
		}); err != nil {
			t.Fatal(err)
		}
	}
	server, err := apiserver.NewServer("maintainer-token", nil, func() (*controlplane.Store, error) {
		return store, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	ctx, cancel := apitransport.CallContext(t.Context(), "maintainer-token", false)
	defer cancel()

	if _, err := client.ListWorkItems(ctx, &apiv1.ListWorkItemsRequest{After: -1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative cursor returned %v, want InvalidArgument", err)
	}
	req := &apiv1.ListWorkItemsRequest{Limit: 2}
	for _, tc := range []struct {
		issues []int64
		next   int64
	}{
		{issues: []int64{9, 100}, next: 100},
		{issues: []int64{101}, next: 101},
		{next: 101},
	} {
		page, err := client.ListWorkItems(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		var numbers []int64
		for _, item := range page.GetWorkItems() {
			numbers = append(numbers, item.GetIssue())
		}
		if !slices.Equal(numbers, tc.issues) || page.GetNextAfter() != tc.next {
			t.Fatalf("page after %d = issues %v, cursor %d, want issues %v, cursor %d",
				req.After, numbers, page.GetNextAfter(), tc.issues, tc.next)
		}
		req.After = page.GetNextAfter()
	}
}

func testSyncStore(t *testing.T) *controlplane.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.RecordTarget([]byte("[commands]\ncheck = [\"test\"]\ntimeout = \"1m\"\n[priority]\nfield = \"Priority\"\noptions = [\"p0\"]\n[labels]\ndesign = [\"design\"]\nspike = [\"spike\"]\nbug = [\"bug\"]\narea_prefix = \"area/\"\n"), "config"); err != nil {
		t.Fatal(err)
	}
	return store
}

// Reject invalid reset requests before looking up the item, and distinguish
// a valid request for an unknown issue from a malformed one.
func TestResetCountersValidation(t *testing.T) {
	store := testSyncStore(t)
	server, err := apiserver.NewServer("maintainer-token", nil, func() (*controlplane.Store, error) {
		return store, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer maintainer-token")
	for _, tc := range []struct {
		name   string
		number int32
		key    string
		code   codes.Code
	}{
		{"zero number", 0, "reset-1", codes.InvalidArgument},
		{"negative number", -1, "reset-1", codes.InvalidArgument},
		{"blank key", 123, " \t\u00a0", codes.InvalidArgument},
		{"long key in bytes", 123, strings.Repeat("é", 65), codes.InvalidArgument},
		{"unknown issue", 123, strings.Repeat("é", 64), codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.ResetCounters(ctx, &apiv1.ResetCountersRequest{Number: tc.number, Key: tc.key})
			if status.Code(err) != tc.code {
				t.Fatalf("ResetCounters = %v, want %v", err, tc.code)
			}
		})
	}
}

func TestSyncUsesAuthenticatedRunnerName(t *testing.T) {
	store := testSyncStore(t)
	var active atomic.Pointer[controlplane.Leases]
	server, err := apiserver.NewServer("maintainer-token", map[string]string{
		"a": "a-token",
		"b": "b-token",
	}, func() (*controlplane.Store, error) { return store, nil }, active.Load)
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sync := func(token, build string) error {
		auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		_, err := client.Sync(auth, &apiv1.SyncRequest{Build: build})
		return err
	}

	if err := sync("maintainer-token", ""); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("maintainer Sync = %v, want PermissionDenied", err)
	}
	if err := sync("a-token", ""); status.Code(err) != codes.Unavailable {
		t.Fatalf("Sync before leases are ready = %v, want Unavailable", err)
	}
	active.Store(controlplane.NewLeases(store, controlplane.LeaseConfig{}))
	if err := sync("maintainer-token", ""); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("maintainer Sync with leases ready = %v, want PermissionDenied", err)
	}
	for _, runner := range []string{"a", "b"} {
		if err := sync(runner+"-token", "build-"+runner); err != nil {
			t.Fatal(err)
		}
	}
	for _, runner := range []string{"a", "b"} {
		resource, err := store.Get(ctx, controlplane.Key{Kind: controlplane.Runner, ID: runner})
		if err != nil || resource.Phase != "healthy" || !strings.Contains(string(resource.Data), `"build":"build-`+runner+`"`) {
			t.Fatalf("runner %s = %+v, error = %v", runner, resource, err)
		}
	}
}

func syncWithLeases(t *testing.T, leases *controlplane.Leases) func(*apiv1.SyncRequest) *apiv1.SyncResponse {
	t.Helper()
	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token"},
		func() (*controlplane.Store, error) { return nil, nil }, func() *controlplane.Leases { return leases })
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	return func(request *apiv1.SyncRequest) *apiv1.SyncResponse {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer a-token")
		reply, err := client.Sync(auth, request)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
}

func TestSyncReleasesListedDoneAndMissingWorkItems(t *testing.T) {
	store := testSyncStore(t)
	for id, phase := range map[string]string{"closed": controlplane.WorkItemDone, "open": "to-plan"} {
		key := controlplane.Key{Kind: controlplane.WorkItem, ID: id}
		if _, err := store.Write(t.Context(), key, controlplane.Change{Phase: phase, Cause: "test setup"}); err != nil {
			t.Fatal(err)
		}
	}
	sync := syncWithLeases(t, controlplane.NewLeases(store, controlplane.LeaseConfig{}))
	request := &apiv1.SyncRequest{WorkItems: []string{"closed", "open", "missing", ""}}
	if got, want := sync(request).GetReleased(), []string{"closed", "missing"}; !slices.Equal(got, want) {
		t.Fatalf("released = %q, want %q", got, want)
	}
	if got := sync(&apiv1.SyncRequest{}).GetReleased(); len(got) != 0 {
		t.Fatalf("released with no listed items = %q, want empty", got)
	}
}

func TestSyncCarriesTargetConfiguration(t *testing.T) {
	store := testSyncStore(t)
	data := []byte(`
[environment]
shell = "delivery"
systems = ["x86_64-linux", "aarch64-linux"]
cache_variable = "REPO_CACHE"
paths = ["/dev/kvm"]
[commands]
prepare = ["prepare", "argument with spaces"]
refresh = ["refresh"]
fix = [["format", "."], ["generate"]]
context = ["context"]
focused = ["focused"]
check = ["check"]
timeout = "1m500ms"
[check]
flakes = "dev/flakes.txt"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
`)
	if err := store.RecordTarget(data, "config-head"); err != nil {
		t.Fatal(err)
	}
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "1", Role: "author", StartHead: "work-head"},
	}); err != nil {
		t.Fatal(err)
	}
	got := syncWithLeases(t, leases)(&apiv1.SyncRequest{}).GetGranted()
	if len(got) != 1 {
		t.Fatalf("granted %d leases, want 1", len(got))
	}
	want := &apiv1.Lease{
		Kind:                 apitransport.KindRole,
		AttemptId:            got[0].GetAttemptId(),
		Generation:           1,
		WorkItem:             "1",
		Role:                 "author",
		TimeLeftMillis:       (45 * time.Minute).Milliseconds(),
		StartHead:            "work-head",
		Prepare:              &apiv1.Command{Args: []string{"prepare", "argument with spaces"}},
		Refresh:              &apiv1.Command{Args: []string{"refresh"}},
		Fix:                  []*apiv1.Command{{Args: []string{"format", "."}}, {Args: []string{"generate"}}},
		Context:              &apiv1.Command{Args: []string{"context"}},
		Focused:              &apiv1.Command{Args: []string{"focused"}},
		Check:                &apiv1.Command{Args: []string{"check"}},
		CommandTimeoutMillis: 60500,
		Flakes:               "dev/flakes.txt",
		Environment: &apiv1.Environment{
			Shell:         "delivery",
			Systems:       []string{"x86_64-linux", "aarch64-linux"},
			CacheVariable: "REPO_CACHE",
			Paths:         []string{"/dev/kvm"},
		},
		ConfigCommit:    "config-head",
		RoundLimit:      3,
		WorldHoldMillis: 7_200_000,
	}
	if !proto.Equal(got[0], want) {
		t.Fatalf("lease = %v, want %v", got[0], want)
	}
}

func TestSyncCarriesReviewedHead(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "1", Role: "rechecker", StartHead: "current", ReviewedHead: "reviewed"},
	}); err != nil {
		t.Fatal(err)
	}
	got := syncWithLeases(t, leases)(&apiv1.SyncRequest{}).GetGranted()
	if len(got) != 1 || got[0].GetReviewedHead() != "reviewed" || got[0].GetStartHead() != "current" {
		t.Fatalf("granted leases = %v, want one rechecker lease with both heads", got)
	}
}

func TestSyncMarksHostOperations(t *testing.T) {
	const worldHold = 90 * time.Minute
	base := "[commands]\ncheck = [\"check\"]\ntimeout = \"1m\"\n" +
		"[gates.b]\ncommand = [\"gate-b\"]\ntimeout = \"2m\"\n" +
		"[gates.a]\ncommand = [\"gate-a\"]\ntimeout = \"3m\"\nhost = true\nrequires = [\"libvirt\"]\n" +
		"request = { select = \"^TestA\", max = " + strconv.Itoa(math.MaxInt) + " }\n" +
		"[journeys]\nbuild = [\"build\"]\nup = [\"up\"]\nclean = [\"clean\"]\ntimeout = \"4m\"\nrequires = [\"images\"]\n"
	for _, tc := range []struct {
		name, config string
		buildHost    bool
	}{
		{"marked build", base + "build_host = true\n", true},
		{"unmarked build", base, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testSyncStore(t)
			if err := store.RecordTarget([]byte(tc.config+"[priority]\nfield = \"Priority\"\noptions = [\"p0\"]\n[labels]\ndesign = [\"design\"]\nspike = [\"spike\"]\nbug = [\"bug\"]\narea_prefix = \"area/\"\n"), "config-head"); err != nil {
				t.Fatal(err)
			}
			leases := controlplane.NewLeases(store, controlplane.LeaseConfig{WorldHold: worldHold})
			if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: "1", Role: "author"}}); err != nil {
				t.Fatal(err)
			}
			got := syncWithLeases(t, leases)(&apiv1.SyncRequest{}).GetGranted()
			if len(got) != 1 {
				t.Fatalf("granted %d leases, want 1", len(got))
			}
			lease := got[0]
			wantGates := []*apiv1.Gate{
				{
					Name:          "a",
					Command:       &apiv1.Command{Args: []string{"gate-a"}, Host: true},
					TimeoutMillis: (3 * time.Minute).Milliseconds(),
					Request:       &apiv1.GateRequest{Select: "^TestA", Max: math.MaxInt},
					Requires:      []string{"libvirt"},
				},
				{Name: "b", Command: &apiv1.Command{Args: []string{"gate-b"}}, TimeoutMillis: (2 * time.Minute).Milliseconds()},
			}
			if len(lease.GetGates()) != len(wantGates) {
				t.Fatalf("gates = %v, want %v", lease.GetGates(), wantGates)
			}
			for i, want := range wantGates {
				if !proto.Equal(lease.GetGates()[i], want) {
					t.Errorf("gate %d = %v, want %v", i, lease.GetGates()[i], want)
				}
			}
			for name, want := range map[string]*apiv1.Command{
				"build": {Args: []string{"build"}, Host: tc.buildHost},
				"up":    {Args: []string{"up"}, Host: true},
				"clean": {Args: []string{"clean"}, Host: true},
				"check": {Args: []string{"check"}},
			} {
				got := map[string]*apiv1.Command{
					"build": lease.GetJourneyBuild(),
					"up":    lease.GetJourneyUp(),
					"clean": lease.GetJourneyClean(),
					"check": lease.GetCheck(),
				}[name]
				if !proto.Equal(got, want) {
					t.Errorf("%s = %v, want %v", name, got, want)
				}
			}
			if !slices.Equal(lease.GetJourneyRequires(), []string{"images"}) {
				t.Errorf("journey requires = %q, want images", lease.GetJourneyRequires())
			}
			if lease.GetJourneyTimeoutMillis() != (4 * time.Minute).Milliseconds() {
				t.Errorf("journey timeout = %d", lease.GetJourneyTimeoutMillis())
			}
			if got, want := lease.GetWorldHoldMillis(), worldHold.Milliseconds(); got != want {
				t.Errorf("world hold = %d ms, want %d ms", got, want)
			}
		})
	}
}

func queueLargeSyncBriefs(t *testing.T, leases *controlplane.Leases) string {
	t.Helper()
	brief := strings.Repeat("x", 300<<10)
	for i := range 4 {
		if err := leases.Want(controlplane.Job{
			Grant: controlplane.Grant{WorkItem: strconv.Itoa(i), Role: "author"},
			Brief: brief,
			Slots: map[string]int{"agent": 1},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return brief
}

func TestSyncOnlyCommitsGrantsThatFit(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	brief := queueLargeSyncBriefs(t, leases)
	request := &apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": 4}}
	first := sync(request).GetGranted()
	if len(first) != 3 {
		t.Fatalf("first reply granted %d leases, want 3", len(first))
	}
	second := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": 1}}).GetGranted()
	if len(second) != 1 || second[0].GetWorkItem() != "3" || second[0].GetGeneration() != 1 || second[0].GetBrief() != brief {
		t.Fatalf("remaining work was not delivered as a first grant: %d leases", len(second))
	}
	attempt, err := store.Attempt(t.Context(), second[0].GetAttemptId())
	if err != nil || attempt.Generation != 1 || attempt.WorkItem != "3" {
		t.Fatalf("persisted remaining attempt = %+v, error = %v", attempt, err)
	}
}

func TestSyncKeepsReplySpaceAfterGrantRejectedAtCommit(t *testing.T) {
	store := testSyncStore(t)
	const blockedIssue = 1
	blockedItem := controlplane.IssueKey(blockedIssue).ID
	var published atomic.Bool
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{
		Admit: func(grant controlplane.Grant) bool {
			if grant.WorkItem == blockedItem {
				// Publish the blocker after the early check so it takes effect at commit.
				published.Store(store.ReplaceDependencies(store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{
					blockedIssue: {Waiting: true},
				}))
			}
			return true
		},
	})
	sync := syncWithLeases(t, leases)
	brief := queueLargeSyncBriefs(t, leases)
	if err := leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "4", Role: "author"},
		Brief: brief,
		Slots: map[string]int{"agent": 1},
	}); err != nil {
		t.Fatal(err)
	}

	reply := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": 5}})
	if !published.Load() {
		t.Fatal("blocker for item 1 was not published during grant admission")
	}
	var items []string
	for _, lease := range reply.GetGranted() {
		items = append(items, lease.GetWorkItem())
	}
	if !slices.Equal(items, []string{"0", "2", "3"}) {
		t.Fatalf("first reply granted %v, want [0 2 3]", items)
	}
	if size := proto.Size(reply); size > apitransport.MaxMessageSize {
		t.Fatalf("first reply size = %d, limit %d", size, apitransport.MaxMessageSize)
	}
	if attempts, err := store.WorkItemAttempts(t.Context(), blockedItem); err != nil || len(attempts) != 0 {
		t.Fatalf("attempts for item 1 = %v, error = %v", attempts, err)
	}
	second := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": 1}}).GetGranted()
	if len(second) != 1 || second[0].GetWorkItem() != "4" || second[0].GetGeneration() != 1 {
		t.Fatalf("second reply granted %d leases, want only item 4 at generation 1", len(second))
	}
}

// Queued context must be independent of the caller's slices, and an empty
// finding must keep its position in the wire representation.
func TestSyncCarriesLeaseResultContext(t *testing.T) {
	leases := controlplane.NewLeases(testSyncStore(t), controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	site, err := field.NewLocation("main.go", 2, func(string) (int, bool) { return 2, true })
	if err != nil {
		t.Fatal(err)
	}
	resultContext := &controlplane.ResultContext{
		LaterRound:        true,
		EarlierFindings:   3,
		Elsewhere:         [][]field.Location{{site}, nil},
		OpenIssues:        [][]int{{123}, nil},
		FollowUpKeys:      []string{"fix-parser"},
		SpikeDependants:   []int{12},
		SpikeFiledByLoop:  true,
		RequiredSection:   "Done when",
		ReleaseCandidates: []int{18, 14},
		ReleaseCapacity:   3,
		Refusal:           true,
	}
	for _, job := range []controlplane.Job{
		{Grant: controlplane.Grant{WorkItem: "a", Role: "checker"}, ResultContext: resultContext},
		{Grant: controlplane.Grant{WorkItem: "b", Role: "reviewer"}},
	} {
		if err := leases.Want(job); err != nil {
			t.Fatal(err)
		}
	}
	resultContext.EarlierFindings = 0
	resultContext.Elsewhere[0][0] = field.Location{}
	resultContext.Elsewhere[1] = []field.Location{site}
	resultContext.OpenIssues[0][0] = 124
	resultContext.OpenIssues[1] = []int{125}
	resultContext.FollowUpKeys[0] = "changed"
	resultContext.SpikeDependants[0] = 13
	resultContext.ReleaseCandidates[0] = 22
	resultContext.ReleaseCapacity = 1
	resultContext.Refusal = false

	granted := sync(&apiv1.SyncRequest{}).GetGranted()
	if len(granted) != 2 || granted[0].GetWorkItem() != "a" || granted[1].GetWorkItem() != "b" {
		t.Fatalf("granted %v, want leases for a and b in order", granted)
	}
	want := &apiv1.ResultContext{
		LaterRound:        true,
		EarlierFindings:   3,
		FollowUpKeys:      []string{"fix-parser"},
		SpikeDependants:   []int64{12},
		SpikeFiledByLoop:  true,
		RequiredSection:   "Done when",
		ReleaseCandidates: []int64{18, 14},
		ReleaseCapacity:   3,
		Refusal:           true,
		Elsewhere:         []*apiv1.ResultContext_Finding{{Sites: []*apiv1.ResultContext_Finding_Site{{Path: "main.go", Line: 2}}, OpenIssues: []int64{123}}, {}},
	}
	if got := granted[0].GetResultContext(); !proto.Equal(got, want) {
		t.Errorf("result context = %v, want %v", got, want)
	}
	if got := granted[1].GetResultContext(); got != nil {
		t.Errorf("result context = %v, want absent", got)
	}
}

// Omitting the context from reply sizing would consume both jobs in one sync.
func TestSyncOnlyCommitsGrantsWithResultContextThatFit(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	key := strings.Repeat("x", apitransport.MaxMessageSize/2)
	for _, item := range []string{"a", "b"} {
		if err := leases.Want(controlplane.Job{
			Grant:         controlplane.Grant{WorkItem: item, Role: "checker"},
			ResultContext: &controlplane.ResultContext{FollowUpKeys: []string{key}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []string{"a", "b"} {
		reply := sync(&apiv1.SyncRequest{})
		if size := proto.Size(reply); size > apitransport.MaxMessageSize || len(reply.GetGranted()) != 1 {
			t.Fatalf("granted %d leases in %d bytes, want one grant within the reply limit", len(reply.GetGranted()), size)
		}
		grant := reply.GetGranted()[0]
		contextMatches := slices.Equal(grant.GetResultContext().GetFollowUpKeys(), []string{key})
		if grant.GetWorkItem() != item || grant.GetGeneration() != 1 || !contextMatches {
			t.Fatalf("unexpected grant for %q: item %q, generation %d, context matches = %t",
				item, grant.GetWorkItem(), grant.GetGeneration(), contextMatches)
		}
		attempt, err := store.Attempt(t.Context(), grant.GetAttemptId())
		if err != nil || attempt.Generation != 1 || attempt.WorkItem != item {
			t.Fatalf("persisted attempt = %+v, error = %v", attempt, err)
		}
	}
}

// The cap is inclusive, and admission must count the files in each grant.
func TestSyncGrantsLeaseFilesAtTheLimit(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)

	const name = "build.log"
	data := bytes.Repeat([]byte{0xff}, apitransport.MaxLeaseFilesSize)
	files := map[string][]byte{name: data}
	overhead := apitransport.LeaseFilesSize(files) - len(data)
	files[name] = data[:apitransport.MaxLeaseFilesSize-overhead]
	if size := apitransport.LeaseFilesSize(files); size != apitransport.MaxLeaseFilesSize {
		t.Fatalf("file fixture encodes to %d bytes, want %d", size, apitransport.MaxLeaseFilesSize)
	}
	const brief = "Read the build log and fix the failure."
	for _, item := range []string{"a", "b"} {
		if err := leases.Want(controlplane.Job{
			Grant: controlplane.Grant{WorkItem: item, Role: "author"},
			Brief: brief,
			Files: files,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []string{"a", "b"} {
		reply := sync(&apiv1.SyncRequest{})
		if size := proto.Size(reply); size > apitransport.MaxMessageSize || len(reply.GetGranted()) != 1 {
			t.Fatalf("granted %d leases in %d bytes, want one grant within the reply limit", len(reply.GetGranted()), size)
		}
		grant := reply.GetGranted()[0]
		if grant.GetWorkItem() != item || grant.GetGeneration() != 1 || grant.GetBrief() != brief ||
			len(grant.GetFiles()) != 1 || !bytes.Equal(grant.GetFiles()[name], files[name]) {
			t.Fatalf("unexpected grant for %q: item %q, generation %d, brief %q, %d files",
				item, grant.GetWorkItem(), grant.GetGeneration(), grant.GetBrief(), len(grant.GetFiles()))
		}
	}
}

// Trimming against the remaining space would grant the third job with a short log.
func TestSyncDefersLeaseFilesThatFitAlone(t *testing.T) {
	leases := controlplane.NewLeases(testSyncStore(t), controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	const name = "build.log"
	const brief = "Read the build log and fix the failure."
	files := map[string][]byte{name: bytes.Repeat([]byte("log\n"), apitransport.MaxLeaseFilesSize/5)}
	size := proto.Size(&apiv1.Lease{Kind: apitransport.KindRole, Brief: brief, Files: files})
	if apitransport.LeaseFilesSize(files) > apitransport.MaxLeaseFilesSize ||
		2*size >= apitransport.MaxMessageSize || 3*size <= apitransport.MaxMessageSize {
		t.Fatal("fixture must fit the file limit and leave room for two of three leases")
	}
	for _, item := range []string{"a", "b", "c"} {
		if err := leases.Want(controlplane.Job{
			Grant:         controlplane.Grant{WorkItem: item, Role: "author"},
			Brief:         brief,
			Files:         files,
			TrimFileTails: true,
			Slots:         map[string]int{"agent": 1},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		slots int32
		items []string
	}{
		{slots: 3, items: []string{"a", "b"}},
		{slots: 1, items: []string{"c"}},
	} {
		reply := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": tc.slots}})
		if size := proto.Size(reply); size > apitransport.MaxMessageSize || len(reply.GetGranted()) != len(tc.items) {
			t.Fatalf("granted %d leases in %d bytes, want %d within the reply limit", len(reply.GetGranted()), size, len(tc.items))
		}
		for i, item := range tc.items {
			grant := reply.GetGranted()[i]
			if grant.GetWorkItem() != item || grant.GetGeneration() != 1 || grant.GetBrief() != brief ||
				len(grant.GetFiles()) != 1 || !bytes.Equal(grant.GetFiles()[name], files[name]) {
				t.Fatalf("unexpected grant for %q: item %q, generation %d, log size %d",
					item, grant.GetWorkItem(), grant.GetGeneration(), len(grant.GetFiles()[name]))
			}
		}
	}
}

// Reject trimming a whole record or shortening tails to fit a lease after
// another grant when it would get longer tails alone.
func TestSyncTrimsLeaseFilesToFitAlone(t *testing.T) {
	leases := controlplane.NewLeases(testSyncStore(t), controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	const recordName = "calls.json"
	files := map[string][]byte{
		"build.log": append(bytes.Repeat([]byte("a"), apitransport.MaxLeaseFilesSize/4), 'x'),
		"test.log":  append(bytes.Repeat([]byte("b"), apitransport.MaxLeaseFilesSize/4), 'y'),
		recordName:  []byte(`[{"number":1,"output":"` + strings.Repeat("c", apitransport.MaxLeaseFilesSize*2/5) + `"}]`),
	}
	brief := strings.Repeat("x", apitransport.MaxMessageSize*3/4)
	if apitransport.LeaseFilesSize(files) > apitransport.MaxLeaseFilesSize ||
		proto.Size(&apiv1.Lease{Kind: apitransport.KindRole, Brief: brief, Files: files}) <= apitransport.MaxMessageSize {
		t.Fatal("fixture must fit the file limit but exceed the reply limit")
	}
	queue := func(item, brief string, files map[string][]byte) {
		t.Helper()
		var whole []string
		if files != nil {
			whole = []string{recordName}
		}
		if err := leases.Want(controlplane.Job{
			Grant:         controlplane.Grant{WorkItem: item, Role: "author"},
			Brief:         brief,
			Files:         files,
			TrimFileTails: true,
			WholeFiles:    whole,
			Slots:         map[string]int{"agent": 1},
		}); err != nil {
			t.Fatal(err)
		}
		if len(whole) != 0 {
			whole[0] = "test.log"
		}
	}
	oneGrant := func(item string, slots int32) *apiv1.Lease {
		t.Helper()
		reply := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": slots}})
		if size := proto.Size(reply); size > apitransport.MaxMessageSize || len(reply.GetGranted()) != 1 {
			t.Fatalf("granted %d leases in %d bytes, want one within the reply limit", len(reply.GetGranted()), size)
		}
		grant := reply.GetGranted()[0]
		if grant.GetWorkItem() != item || grant.GetGeneration() != 1 {
			t.Fatalf("grant for %q: item %q, generation %d", item, grant.GetWorkItem(), grant.GetGeneration())
		}
		return grant
	}
	queue("a", brief, files)
	alone := oneGrant("a", 1)
	tailSize := len(alone.GetFiles()["build.log"])
	if alone.GetBrief() != brief || len(alone.GetFiles()) != len(files) {
		t.Fatal("trimmed grant lost its brief or files")
	}
	for name, original := range files {
		tail := alone.GetFiles()[name]
		if name == recordName {
			if !bytes.Equal(tail, original) {
				t.Fatal("trimmed the whole call record")
			}
			continue
		}
		if len(tail) == 0 || len(tail) >= len(original) || len(tail) != tailSize || !bytes.HasSuffix(original, tail) {
			t.Fatalf("file %q did not retain a common tail: %d bytes of %d", name, len(tail), len(original))
		}
	}

	queue("b", strings.Repeat("s", apitransport.MaxMessageSize/16), nil)
	queue("c", brief, files)
	oneGrant("b", 2)
	deferred := oneGrant("c", 1)
	if deferred.GetBrief() != brief || len(deferred.GetFiles()) != len(files) {
		t.Fatal("deferred grant lost its brief or files")
	}
	for name, tail := range alone.GetFiles() {
		if !bytes.Equal(deferred.GetFiles()[name], tail) {
			t.Fatalf("deferred file %q has %d bytes, want the same %d-byte tail as the grant alone", name, len(deferred.GetFiles()[name]), len(tail))
		}
	}
}

// Reject dropping a busy alternative's total slots or screening flag while
// decoding a sync request. Its free slots alone cannot place the journey.
func TestSyncUsesBusyJourneyRunnerCapacity(t *testing.T) {
	leases := controlplane.NewLeases(testSyncStore(t), controlplane.LeaseConfig{})
	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token", "b": "b-token"},
		func() (*controlplane.Store, error) { return nil, nil }, func() *controlplane.Leases { return leases })
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	sync := func(token string, req *apiv1.SyncRequest) []*apiv1.Lease {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		reply, err := client.Sync(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), req)
		if err != nil {
			t.Fatal(err)
		}
		return reply.GetGranted()
	}
	busy := &apiv1.SyncRequest{
		Labels:                     []string{"images"},
		TotalSlots:                 map[string]int32{"vm": 2},
		SupportsScreenedWorldCalls: true,
	}
	sync("b-token", busy)
	if err := leases.Want(controlplane.Job{
		Grant:        controlplane.Grant{WorkItem: "1", Role: "journey-runner"},
		JourneySetup: &target.UpSetup{Nodes: 2},
		Slots:        map[string]int{"vm": 2},
		Labels:       []string{"images"},
		AvoidRunners: []string{"a"},
	}); err != nil {
		t.Fatal(err)
	}
	ready := proto.CloneOf(busy)
	ready.FreeSlots = map[string]int32{"vm": 2}
	if grants := sync("a-token", ready); len(grants) != 0 {
		t.Fatalf("avoided runner got %d grants while a capable runner was busy", len(grants))
	}
	if grants := sync("b-token", ready); len(grants) != 1 || grants[0].GetJourneySetup().GetNodes() != 2 {
		t.Fatalf("capable runner got %v, want one journey with two nodes", grants)
	}
}

func TestSyncReservesReplySpaceForReleasedWorkItems(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	brief := queueLargeSyncBriefs(t, leases)
	items := []string{strings.Repeat("a", 150<<10), strings.Repeat("b", 150<<10)}
	first := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": 4}, WorkItems: items})
	if got := first.GetReleased(); !slices.Equal(got, items) {
		t.Fatal("reply did not release all listed items")
	}
	if got := len(first.GetGranted()); got != 2 {
		t.Fatalf("first reply granted %d leases, want 2 with the releases", got)
	}
	second := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": 2}}).GetGranted()
	if len(second) != 2 {
		t.Fatalf("second reply granted %d leases, want 2 remaining", len(second))
	}
	for i, lease := range second {
		if want := strconv.Itoa(i + 2); lease.GetWorkItem() != want || lease.GetGeneration() != 1 || lease.GetBrief() != brief {
			t.Fatalf("remaining work item %q was not delivered as a first grant", want)
		}
	}
}

// Counting only names and contents admits demands whose map framing exceeds the cap.
func TestWantCountsLeaseFileFraming(t *testing.T) {
	const count = 50_000
	files := make(map[string][]byte, count)
	var rawSize int
	for i := range count {
		name := strconv.Itoa(i)
		files[name] = nil
		rawSize += len(name)
	}
	encodedSize := proto.Size(&apiv1.Lease{Kind: apitransport.KindRole, Files: files})
	if rawSize >= apitransport.MaxLeaseFilesSize || encodedSize <= apitransport.MaxLeaseFilesSize {
		t.Fatalf("file fixture has %d raw bytes and %d encoded, want to straddle the cap", rawSize, encodedSize)
	}
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "a", Role: "author"},
		Files: files,
	}); err == nil {
		t.Fatal("accepted lease files whose encoding exceeds the cap")
	}
}

func TestSyncIgnoresInvalidResultsAndRenewsOtherLeases(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	for _, item := range []string{"a", "b", "c"} {
		if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: item, Role: "author"}}); err != nil {
			t.Fatal(err)
		}
	}
	granted := sync(&apiv1.SyncRequest{}).GetGranted()
	if len(granted) != 3 {
		t.Fatalf("granted %d leases, want 3", len(granted))
	}
	request := &apiv1.SyncRequest{}
	for i, result := range []*apiv1.AttemptResult{
		{Kind: apitransport.KindRole, Outcome: "invented", Body: []byte(`{}`)},
		{Kind: apitransport.KindRole, Outcome: "done", Body: []byte(`{`)},
		nil,
	} {
		request.Attempts = append(request.Attempts, &apiv1.AttemptReport{
			AttemptId:  granted[i].GetAttemptId(),
			Generation: granted[i].GetGeneration(),
			Result:     result,
		})
	}

	reply := sync(request)
	if len(reply.GetAcknowledged()) != 0 {
		t.Fatalf("invalid results were acknowledged: %v", reply.GetAcknowledged())
	}
	for _, lease := range granted {
		record, err := store.Attempt(t.Context(), lease.GetAttemptId())
		if err != nil || record.State != measures.StateOpen || record.Outcome != "" || len(record.Result) != 0 || record.Renewed.IsZero() {
			t.Fatalf("attempt %q did not remain open and renew: %+v, %v", lease.GetWorkItem(), record, err)
		}
	}

	request.Attempts[0].Result = &apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "done", Body: []byte(`{}`), UsageFinal: true, UsageSequence: 1}
	sync(request)
	record, err := store.Attempt(t.Context(), granted[0].GetAttemptId())
	if err != nil || record.State != measures.StateEnded || !record.UsageFinal {
		t.Fatalf("corrected final result = %+v, error = %v", record, err)
	}
}

func TestUploadValidatesHolderAndPayload(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "1", Role: "author", StartHead: "start-head"},
		Slots: map[string]int{"agent": 1},
	}); err != nil {
		t.Fatal(err)
	}
	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token", "b": "b-token"},
		func() (*controlplane.Store, error) { return store, nil }, func() *controlplane.Leases { return leases })
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	auth := func(token string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	res, err := client.Sync(auth("a-token"), &apiv1.SyncRequest{FreeSlots: map[string]int32{"agent": 1}})
	if err != nil || len(res.GetGranted()) != 1 {
		t.Fatalf("grant = %v (error %v)", res, err)
	}
	lease := res.GetGranted()[0]
	if lease.GetStartHead() != "start-head" {
		t.Fatalf("grant start head = %q, want start-head", lease.GetStartHead())
	}
	if lease.GetPrepare() != nil || lease.GetRefresh() != nil || len(lease.GetFix()) != 0 ||
		lease.GetContext() != nil || lease.GetFocused() != nil ||
		len(lease.GetGates()) != 0 || lease.GetJourneyBuild() != nil || lease.GetJourneyUp() != nil || lease.GetJourneyClean() != nil {
		t.Fatalf("omitted operations should have no command on the lease: %v", lease)
	}

	for _, tc := range []struct {
		name, token, kind, data string
		sequence                int64
		code                    codes.Code
	}{
		{"maintainer", "maintainer-token", "usage", "{}", 1, codes.PermissionDenied},
		{"other runner", "b-token", "usage", "{}", 1, codes.PermissionDenied},
		{"unknown kind", "a-token", "unknown", "{}", 1, codes.InvalidArgument},
		{"malformed JSON", "a-token", "usage", "{", 1, codes.InvalidArgument},
		{"unknown terminal cause", "a-token", apitransport.EventTerminal, `{"cause":"unknown"}`, 1, codes.InvalidArgument},
		{"invalid sequence", "a-token", "usage", "{}", 0, codes.InvalidArgument},
		{"gap", "a-token", "usage", "{}", 2, codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Upload(auth(tc.token), &apiv1.UploadRequest{
				AttemptId:  lease.GetAttemptId(),
				Generation: lease.GetGeneration(),
				Body: &apiv1.UploadRequest_Events{Events: &apiv1.EventBatch{Events: []*apiv1.AttemptEvent{{
					Sequence: tc.sequence,
					Kind:     tc.kind,
					Data:     []byte(tc.data),
				}}}},
			})
			if code := status.Code(err); code != tc.code {
				t.Fatalf("Upload status = %s, want %s (error %v)", code, tc.code, err)
			}
		})
	}
	events, err := store.AttemptEvents(ctx, lease.GetAttemptId())
	if err != nil || len(events) != 0 {
		t.Fatalf("rejected uploads stored %v (error %v)", events, err)
	}

	file := map[string][]byte{"failure.md": []byte("x")}
	for _, tc := range []struct {
		name  string
		token string
		gen   int64
		body  *apiv1.UploadRequest
		code  codes.Code
	}{
		{"round zero", "a-token", 0, &apiv1.UploadRequest{Body: &apiv1.UploadRequest_RoundFiles{RoundFiles: &apiv1.RoundFiles{Files: file}}}, codes.InvalidArgument},
		{"no files", "a-token", 0, &apiv1.UploadRequest{Body: &apiv1.UploadRequest_RoundFiles{RoundFiles: &apiv1.RoundFiles{Round: 1}}}, codes.InvalidArgument},
		{"empty name", "a-token", 0, roundFiles(map[string][]byte{"": []byte("x")}), codes.InvalidArgument},
		{"dot name", "a-token", 0, roundFiles(map[string][]byte{"..": []byte("x")}), codes.InvalidArgument},
		{"path name", "a-token", 0, roundFiles(map[string][]byte{"a/b": []byte("x")}), codes.InvalidArgument},
		{"NUL name", "a-token", 0, roundFiles(map[string][]byte{"a\x00b": []byte("x")}), codes.InvalidArgument},
		{"stale round files", "a-token", 1, roundFiles(file), codes.PermissionDenied},
		{"other runner round files", "b-token", 0, roundFiles(file), codes.PermissionDenied},
		{"missing command name", "a-token", 0, commandResultBody("", "passed", "digest"), codes.InvalidArgument},
		{"missing machine digest", "a-token", 0, commandResultBody("prepare", "passed", ""), codes.InvalidArgument},
		{"invalid command outcome", "a-token", 0, commandResultBody("prepare", "bogus", "digest"), codes.InvalidArgument},
		{"other runner command result", "b-token", 0, commandResultBody("prepare", "passed", "digest"), codes.PermissionDenied},
		{"zero world call number", "a-token", 0, worldCallBody(0, 1, 0), codes.InvalidArgument},
		{"zero world call size", "a-token", 0, worldCallBody(1, 0, 0), codes.InvalidArgument},
		{"negative world call offset", "a-token", 0, worldCallBody(1, 1, -1), codes.InvalidArgument},
		{"stale world call", "a-token", 1, worldCallBody(1, 1, 0), codes.PermissionDenied},
		{"invalid outcome", "a-token", 0, resultBody(&apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "bogus"}), codes.InvalidArgument},
		{"invalid body", "a-token", 0, resultBody(&apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: string(measures.OutcomeDone), Body: []byte("{")}), codes.InvalidArgument},
		{"missing result", "a-token", 0, &apiv1.UploadRequest{Body: &apiv1.UploadRequest_Result{}}, codes.InvalidArgument},
		{"stale result", "a-token", 1, resultBody(&apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: string(measures.OutcomeDone)}), codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.body.AttemptId, tc.body.Generation = lease.GetAttemptId(), lease.GetGeneration()+tc.gen
			if _, err := client.Upload(auth(tc.token), tc.body); status.Code(err) != tc.code {
				t.Fatalf("Upload status = %s, want %s (error %v)", status.Code(err), tc.code, err)
			}
		})
	}
	if files, err := store.AttemptRoundFiles(ctx, lease.GetAttemptId()); err != nil || len(files) != 0 {
		t.Fatalf("rejected uploads stored round files %v (error %v)", files, err)
	}
	if results, err := store.CommandResults(ctx, lease.GetAttemptId()); err != nil || len(results) != 0 {
		t.Fatalf("rejected uploads stored command results %v (error %v)", results, err)
	}
	if record, err := store.Attempt(ctx, lease.GetAttemptId()); err != nil || record.State != measures.StateOpen {
		t.Fatalf("rejected results left attempt %+v (error %v)", record, err)
	}

	valid := roundFiles(file)
	valid.AttemptId, valid.Generation = lease.GetAttemptId(), lease.GetGeneration()
	if res, err := client.Upload(auth("a-token"), valid); err != nil || res.GetRoundFilesEnd() != 1 {
		t.Fatalf("round files upload = %v (error %v), want end 1", res, err)
	}
	done := resultBody(&apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: string(measures.OutcomeDone), Body: []byte(`{"status":"done"}`)})
	done.AttemptId, done.Generation = lease.GetAttemptId(), lease.GetGeneration()
	if _, err := client.Upload(auth("a-token"), done); err != nil {
		t.Fatalf("result upload: %v", err)
	}
	if record, err := store.Attempt(ctx, lease.GetAttemptId()); err != nil || record.State != measures.StateEnded || string(record.Result) != `{"status":"done"}` {
		t.Fatalf("uploaded result left attempt %+v (error %v)", record, err)
	}
}

func worldCallBody(number, size, offset int64) *apiv1.UploadRequest {
	return &apiv1.UploadRequest{Body: &apiv1.UploadRequest_WorldCall{WorldCall: &apiv1.WorldCallChunk{
		Number: number,
		Size:   size,
		Offset: offset,
		Data:   []byte("x"),
	}}}
}

func commandResultBody(name, outcome, digest string) *apiv1.UploadRequest {
	return &apiv1.UploadRequest{Body: &apiv1.UploadRequest_CommandResult{CommandResult: &apiv1.CommandResult{
		Number:        1,
		Name:          name,
		Outcome:       outcome,
		MachineDigest: digest,
	}}}
}

func TestUploadRecordsUnknownKindFailure(t *testing.T) {
	for _, kind := range []string{"", "journey"} {
		t.Run(kind, func(t *testing.T) {
			store := testSyncStore(t)
			leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
			if err := leases.Want(controlplane.Job{
				Grant: controlplane.Grant{WorkItem: "1", Role: "author"},
			}); err != nil {
				t.Fatal(err)
			}
			server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token"},
				func() (*controlplane.Store, error) { return store, nil }, func() *controlplane.Leases { return leases })
			if err != nil {
				t.Fatal(err)
			}
			client := testClient(t, server)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer a-token")
			answer, err := client.Sync(auth, &apiv1.SyncRequest{})
			if err != nil || len(answer.GetGranted()) != 1 {
				t.Fatalf("grant = %v (error %v)", answer, err)
			}
			lease := answer.GetGranted()[0]
			request := resultBody(&apiv1.AttemptResult{Kind: kind, Outcome: "failed", UsageSequence: 1})
			request.AttemptId, request.Generation = lease.GetAttemptId(), lease.GetGeneration()
			if _, err := client.Upload(auth, request); err != nil {
				t.Fatal(err)
			}
			record, err := store.Attempt(ctx, lease.GetAttemptId())
			if err != nil || record.State != measures.StateEnded || record.Outcome != measures.OutcomeFailed {
				t.Fatalf("uploaded unknown kind failure left attempt %+v (error %v)", record, err)
			}
		})
	}
}

func roundFiles(files map[string][]byte) *apiv1.UploadRequest {
	return &apiv1.UploadRequest{Body: &apiv1.UploadRequest_RoundFiles{RoundFiles: &apiv1.RoundFiles{Round: 1, Files: files}}}
}

func resultBody(result *apiv1.AttemptResult) *apiv1.UploadRequest {
	return &apiv1.UploadRequest{Body: &apiv1.UploadRequest_Result{Result: result}}
}

func TestSyncHandsAPushTokenOnlyToARunnerThatAsksForOne(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "1", Role: "author", WritesBranch: true, Branch: "wi-1", StartHead: "start"},
	}); err != nil {
		t.Fatal(err)
	}
	var mints int
	var failMint bool
	mint := func(context.Context) (string, time.Time, error) {
		mints++
		if failMint {
			return "", time.Time{}, errors.New("GitHub unavailable")
		}
		return "push-token", time.Now().Add(time.Hour), nil
	}
	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token"},
		func() (*controlplane.Store, error) { return nil, nil }, func() *controlplane.Leases { return leases },
		apiserver.WithPushTokens(mint))
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	sync := func(request *apiv1.SyncRequest) *apiv1.SyncResponse {
		t.Helper()
		ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer a-token")
		reply, err := client.Sync(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}

	lease := sync(&apiv1.SyncRequest{}).GetGranted()[0]
	report := &apiv1.PushReport{
		AttemptId:  lease.GetAttemptId(),
		Generation: lease.GetGeneration(),
		Number:     1,
		Commit:     "one",
		Replaces:   "start",
		Kind:       "passing",
	}
	// A pending report alone earns no token.
	if reply := sync(&apiv1.SyncRequest{Pushes: []*apiv1.PushReport{report}}); reply.GetPushToken() != nil || mints != 0 {
		t.Fatalf("token %v after %d mints for a sync that did not ask", reply.GetPushToken(), mints)
	}
	reply := sync(&apiv1.SyncRequest{PushWanted: true, Pushes: []*apiv1.PushReport{report}})
	token := reply.GetPushToken()
	if token.GetToken() != "push-token" || token.GetTimeLeftMillis() < (59*time.Minute).Milliseconds() ||
		token.GetTimeLeftMillis() > time.Hour.Milliseconds() {
		t.Fatalf("token = %v, want push-token with about an hour left", token)
	}
	if len(reply.GetPushesAcknowledged()) != 0 {
		t.Fatalf("acknowledged a push whose branch move is pending: %v", reply.GetPushesAcknowledged())
	}

	// A malformed report is dropped, and a failed mint leaves the sync intact.
	failMint = true
	bad := &apiv1.PushReport{AttemptId: lease.GetAttemptId(), Generation: lease.GetGeneration(), Number: 0, Commit: "x", Kind: "passing"}
	reply = sync(&apiv1.SyncRequest{PushWanted: true, Pushes: []*apiv1.PushReport{bad}})
	if reply.GetPushToken() != nil || len(reply.GetPushesAcknowledged()) != 0 {
		t.Fatalf("reply = %v, want neither a token nor an acknowledgement", reply)
	}
}

// Sync must forward the identity and accept passing reports from runners
// that have no identity recorded.
func TestSyncRecordsPassingPushEnvironmentWhenPresent(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "1", Role: "author", WritesBranch: true, Branch: "wi-1", StartHead: "start"},
	}); err != nil {
		t.Fatal(err)
	}
	sync := syncWithLeases(t, leases)
	granted := sync(&apiv1.SyncRequest{}).GetGranted()
	if len(granted) != 1 {
		t.Fatalf("granted %d leases, want 1", len(granted))
	}
	lease := granted[0]
	reports := []*apiv1.PushReport{
		{
			AttemptId:   lease.GetAttemptId(),
			Generation:  lease.GetGeneration(),
			Number:      1,
			Commit:      "one",
			Replaces:    "start",
			Kind:        "passing",
			Environment: "checked-shell",
		},
		{
			AttemptId:  lease.GetAttemptId(),
			Generation: lease.GetGeneration(),
			Number:     2,
			Commit:     "two",
			Replaces:   "one",
			Kind:       "passing",
		},
	}
	sync(&apiv1.SyncRequest{Pushes: reports})
	pushes, err := store.Pushes(t.Context(), lease.GetAttemptId())
	if err != nil || len(pushes) != 2 || pushes[0].Commit != "one" || pushes[1].Commit != "two" {
		t.Fatalf("recorded pushes = (%+v, %v), want both passing reports", pushes, err)
	}
	for _, report := range reports {
		want := report.GetEnvironment()
		identity, known, err := store.CommitEnvironment(t.Context(), report.GetCommit())
		if err != nil || identity != want || known != (want != "") {
			t.Errorf("environment for %s = (%q, %t, %v), want (%q, %t, nil)", report.GetCommit(), identity, known, err, want, want != "")
		}
	}
}

func TestSyncWithoutPushTokensHandsNone(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	reply := syncWithLeases(t, leases)(&apiv1.SyncRequest{PushWanted: true})
	if reply.GetPushToken() != nil {
		t.Fatalf("token = %v from a server with no runner App", reply.GetPushToken())
	}
}

func TestStalledPushTokenMintStillReturnsTheLeaseDecisions(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: "1", Role: "author"}}); err != nil {
		t.Fatal(err)
	}
	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token"},
		func() (*controlplane.Store, error) { return nil, nil }, func() *controlplane.Leases { return leases },
		apiserver.WithPushTokens(func(ctx context.Context) (string, time.Time, error) {
			<-ctx.Done() // GitHub stalls.
			return "", time.Time{}, ctx.Err()
		}))
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)
	// The runner's call has a deadline of its own, as the runner sets one.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer a-token")
	reply, err := client.Sync(ctx, &apiv1.SyncRequest{PushWanted: true})
	if err != nil {
		t.Fatalf("a stalled mint failed the whole sync: %v", err)
	}
	if len(reply.GetGranted()) != 1 || reply.GetPushToken() != nil {
		t.Fatalf("reply = %v, want the grant and no token", reply)
	}
}

func TestSyncCarriesEnvironmentErrorToRunnerAndAttempt(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: "a", Role: "author"}}); err != nil {
		t.Fatal(err)
	}
	labels := []string{"system/x86_64-linux"}
	granted := sync(&apiv1.SyncRequest{Labels: labels}).GetGranted()
	if len(granted) != 1 {
		t.Fatalf("granted %d leases, want 1", len(granted))
	}
	sync(&apiv1.SyncRequest{
		Labels:           labels,
		EnvironmentError: "shell broken",
		Attempts: []*apiv1.AttemptReport{{
			AttemptId:  granted[0].GetAttemptId(),
			Generation: granted[0].GetGeneration(),
			Result:     &apiv1.AttemptResult{Kind: apitransport.KindRole, Outcome: "stopped", UsageSequence: 1, EnvironmentError: "shell broken"},
		}},
	})
	record, err := store.Attempt(t.Context(), granted[0].GetAttemptId())
	if err != nil || record.State != measures.StateEnded || record.EnvironmentError != "shell broken" {
		t.Fatalf("attempt = %+v, error = %v, want it ended carrying the environment error", record, err)
	}

	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: "b", Role: "author"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordTarget([]byte("unknown = true\n"), "rejected"); err == nil {
		t.Fatal("invalid target configuration was accepted")
	}
	held := sync(&apiv1.SyncRequest{Labels: labels, EnvironmentError: "shell broken"})
	if len(held.GetGranted()) != 0 {
		t.Fatalf("granted %v to a system whose shell is held", held.GetGranted())
	}
	if held.GetEnvironment() == nil || held.GetCommandTimeoutMillis() <= 0 || held.GetConfigCommit() != "config" || held.GetRejectedConfigCommit() != "rejected" {
		t.Fatalf("held runner's answer = %v, want recovery settings from config and rejection of rejected", held)
	}
}

// A heartbeat must replace the previous disk status, including when the
// runner reports that the failure and its trash usage have cleared.
func TestSyncReplacesRunnerRemovalStatus(t *testing.T) {
	store := testSyncStore(t)
	sync := syncWithLeases(t, controlplane.NewLeases(store, controlplane.LeaseConfig{}))
	failure := &apiv1.RemovalFailure{
		Path:      "/runner/trash/work-123",
		Reason:    "permission denied",
		Leftovers: []string{"/runner/trash/work-123/file"},
	}
	sync(&apiv1.SyncRequest{
		RemovalFailures: []*apiv1.RemovalFailure{failure},
		DiskBytes:       map[string]int64{"trash": 4096},
		DiskOrphans:     map[string]int64{"work_item": 3, "review": 0},
	})
	read := func() ([]controlplane.RemovalFailure, map[string]int64, map[string]int64) {
		t.Helper()
		resource, err := store.Get(t.Context(), controlplane.Key{Kind: controlplane.Runner, ID: "a"})
		if err != nil {
			t.Fatal(err)
		}
		var status struct {
			RemovalFailures []controlplane.RemovalFailure `json:"removal_failures"`
			DiskBytes       map[string]int64              `json:"disk_bytes"`
			DiskOrphans     map[string]int64              `json:"disk_orphans"`
		}
		if err := json.Unmarshal(resource.Data, &status); err != nil {
			t.Fatal(err)
		}
		return status.RemovalFailures, status.DiskBytes, status.DiskOrphans
	}
	failures, bytes, orphans := read()
	if len(failures) != 1 || failures[0].Path != failure.Path || failures[0].Reason != failure.Reason ||
		!slices.Equal(failures[0].Leftovers, failure.Leftovers) || bytes["trash"] != 4096 ||
		len(orphans) != 2 || orphans["work_item"] != 3 || orphans["review"] != 0 {
		t.Fatalf("runner status = %v, %v, %v", failures, bytes, orphans)
	}
	sync(&apiv1.SyncRequest{})
	if failures, bytes, orphans := read(); len(failures) != 0 || len(bytes) != 0 || len(orphans) != 0 {
		t.Fatalf("runner status after a clean sync = %v, %v, %v", failures, bytes, orphans)
	}
}

// A lease whose reply fills the message budget must still be granted to a
// runner with no environment error: the settings that help a held runner
// recover are not added to the reply of every runner.
func TestSyncGrantsALeaseThatFillsTheReply(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: "probe", Role: "author"}}); err != nil {
		t.Fatal(err)
	}
	reply := sync(&apiv1.SyncRequest{})
	if !reply.GetAcceptsTerminalEvents() {
		t.Fatal("sync did not advertise terminal event support")
	}
	if len(reply.GetGranted()) != 1 || reply.GetEnvironment() != nil || reply.GetCommandTimeoutMillis() != 0 || reply.GetConfigCommit() != "" {
		t.Fatalf("reply = %v, want one lease and no recovery settings", reply)
	}
	// Grow the brief until the reply is within a few bytes of the limit, which
	// is less than the settings would add.
	lease := proto.Clone(reply.GetGranted()[0]).(*apiv1.Lease)
	size := func(n int) int {
		lease.Brief = strings.Repeat("x", n)
		return proto.Size(&apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	}
	n := apitransport.MaxMessageSize
	for size(n) > apitransport.MaxMessageSize-4 {
		n--
	}
	// The probe attempt is still open, so the large lease goes to another item.
	// Its identity is one byte shorter than the probe's, hence the brief.
	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{WorkItem: "large", Role: "author"}, Brief: strings.Repeat("x", n-1)}); err != nil {
		t.Fatal(err)
	}
	reply = sync(&apiv1.SyncRequest{})
	if len(reply.GetGranted()) != 1 || proto.Size(reply) < apitransport.MaxMessageSize-16 {
		t.Fatalf("granted %d leases in a reply of %d bytes, want one that nearly fills the limit", len(reply.GetGranted()), proto.Size(reply))
	}
}

// A malformed rebase answer is a heartbeat. In particular, it cannot end
// the lease with a contradictory status or a second kind of result.
func TestSyncRenewsRebaseWithInvalidResult(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{
		WorkItem:  "1",
		Branch:    "wi-1",
		StartHead: "head",
		Inputs:    controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: "onto"}},
	}}); err != nil {
		t.Fatal(err)
	}
	grants := sync(&apiv1.SyncRequest{FreeSlots: map[string]int32{"build": 1}}).GetGranted()
	if len(grants) != 1 {
		t.Fatalf("got %d grants, want one", len(grants))
	}
	lease := grants[0]
	pushed := &apiv1.RebaseResult{Status: "pushed", Commit: "commit"}
	for _, result := range []*apiv1.AttemptResult{
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: &apiv1.RebaseResult{Status: "unknown"}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: &apiv1.RebaseResult{Status: "pushed", Commit: "commit", Report: "failed"}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: &apiv1.RebaseResult{Status: "conflict", Commit: "commit"}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: &apiv1.RebaseResult{Status: "conflict", Commit: "commit", Omitted: -1}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: &apiv1.RebaseResult{Status: "environment", Log: "failed", Commit: "commit"}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: &apiv1.RebaseResult{Status: "checks", Report: "failed", Log: "log"}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: &apiv1.RebaseResult{Status: "checks", Report: "failed", FixerFolded: true}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: pushed, Gate: &apiv1.GateResult{Status: "error", Error: "gate error"}},
		{Kind: apitransport.KindRebase, Outcome: "done", Rebase: pushed, EnvironmentError: "default shell failed"},
		{Kind: apitransport.KindRebase, Outcome: "failed", Rebase: pushed},
	} {
		answer := sync(&apiv1.SyncRequest{Attempts: []*apiv1.AttemptReport{{
			AttemptId:  lease.GetAttemptId(),
			Generation: lease.GetGeneration(),
			Result:     result,
		}}})
		record, err := store.Attempt(t.Context(), lease.GetAttemptId())
		if err != nil || record.State != measures.StateOpen || record.RebaseResult != nil ||
			len(answer.GetRenewed()) != 1 || len(answer.GetAcknowledged()) != 0 {
			t.Fatalf("invalid result %v did not renew the lease: %+v (%v)", result, record, err)
		}
	}
}

// Malformed turn snapshots cannot delay a valid snapshot or lease renewal.
func TestSyncRebaseTurnUsage(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
	const profile = "test/m/default"
	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{
		WorkItem:  "1",
		Branch:    "wi-1",
		StartHead: "head",
		Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{
			Onto: "onto",
			Turns: []controlplane.TurnGrant{
				{Role: "resolver", Profile: profile},
				{Role: "fixer", Profile: profile},
			},
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	grants := sync(&apiv1.SyncRequest{Labels: []string{"test"}, FreeSlots: map[string]int32{"build": 1}}).GetGranted()
	if len(grants) != 1 {
		t.Fatalf("got %d grants, want one", len(grants))
	}
	lease := grants[0]
	if turns := lease.GetRebaseTurns(); len(turns) != 2 || turns[0].GetRole() != "resolver" || turns[0].GetProfile() != profile ||
		turns[1].GetRole() != "fixer" || turns[1].GetProfile() != profile {
		t.Fatalf("wire turn grants = %v", turns)
	}
	answer := sync(&apiv1.SyncRequest{Attempts: []*apiv1.AttemptReport{{
		AttemptId:  lease.GetAttemptId(),
		Generation: lease.GetGeneration(),
		Turns: []*apiv1.TurnUsage{
			{Role: "fixer", Usage: &apiv1.UsageSnapshot{Sequence: 0, Usage: map[string]*apiv1.Tokens{"m": {Input: 10}}}},
			{Role: "resolver", Final: true, Usage: &apiv1.UsageSnapshot{Sequence: 1, Usage: map[string]*apiv1.Tokens{"m": {Input: 100}}}},
			{Role: "resolver", Usage: &apiv1.UsageSnapshot{Sequence: 2, Usage: map[string]*apiv1.Tokens{"m": {Input: -10}}}},
		},
	}}})
	if renewed := answer.GetRenewed(); len(renewed) != 1 || renewed[0].GetAttemptId() != lease.GetAttemptId() {
		t.Fatalf("turn report did not renew the rebase lease: %v", answer)
	}
	record, err := store.Attempt(t.Context(), lease.GetAttemptId())
	if err != nil || record.State != measures.StateOpen || len(record.Turns) != 1 {
		t.Fatalf("record after mixed valid and invalid reports = %+v (%v)", record, err)
	}
	if turn := record.Turns[0]; turn.Role != "resolver" || turn.Profile != profile || turn.Sequence != 1 || !turn.Final || turn.Usage["m"].Input != 100 {
		t.Fatalf("stored turn = %+v", turn)
	}
}
