package apiserver_test

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

func testClient(t *testing.T, server *grpc.Server) apiv1.APIClient {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	served := make(chan error, 1)
	go func() {
		served <- server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		if err := <-served; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve API: %v", err)
		}
	})

	conn, err := grpc.NewClient("passthrough:///"+listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return apiv1.NewAPIClient(conn)
}

func TestPing(t *testing.T) {
	var held atomic.Bool
	server, err := apiserver.NewServer("maintainer-token", map[string]string{
		"workstation": "workstation-token",
		"laptop":      "laptop-token",
	}, func() error {
		if held.Load() {
			return errors.New("store is missing")
		}
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := testClient(t, server)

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
	return store
}

func TestSyncUsesAuthenticatedRunnerName(t *testing.T) {
	store := testSyncStore(t)
	var active atomic.Pointer[controlplane.Leases]
	server, err := apiserver.NewServer("maintainer-token", map[string]string{
		"a": "a-token", "b": "b-token",
	}, func() error { return nil }, active.Load)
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
		func() error { return nil }, func() *controlplane.Leases { return leases })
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

func TestSyncOnlyCommitsGrantsThatFit(t *testing.T) {
	store := testSyncStore(t)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	sync := syncWithLeases(t, leases)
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
		{Outcome: "invented", Body: []byte(`{}`)},
		{Outcome: "done", Body: []byte(`{`)},
		nil,
	} {
		request.Attempts = append(request.Attempts, &apiv1.AttemptReport{
			AttemptId: granted[i].GetAttemptId(), Generation: granted[i].GetGeneration(), Result: result,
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

	request.Attempts[0].Result = &apiv1.AttemptResult{Outcome: "done", Body: []byte(`{}`), UsageFinal: true, UsageSequence: 1}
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
		func() error { return nil }, func() *controlplane.Leases { return leases })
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

	for _, tc := range []struct {
		name, token, kind, data string
		sequence                int64
		code                    codes.Code
	}{
		{"maintainer", "maintainer-token", "usage", "{}", 1, codes.PermissionDenied},
		{"other runner", "b-token", "usage", "{}", 1, codes.PermissionDenied},
		{"unknown kind", "a-token", "unknown", "{}", 1, codes.InvalidArgument},
		{"malformed JSON", "a-token", "usage", "{", 1, codes.InvalidArgument},
		{"invalid sequence", "a-token", "usage", "{}", 0, codes.InvalidArgument},
		{"gap", "a-token", "usage", "{}", 2, codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Upload(auth(tc.token), &apiv1.UploadRequest{
				AttemptId: lease.GetAttemptId(), Generation: lease.GetGeneration(),
				Body: &apiv1.UploadRequest_Events{Events: &apiv1.EventBatch{Events: []*apiv1.AttemptEvent{{
					Sequence: tc.sequence, Kind: tc.kind, Data: []byte(tc.data),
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
}
