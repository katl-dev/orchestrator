package apiserver_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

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
	})
	if err != nil {
		t.Fatal(err)
	}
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
