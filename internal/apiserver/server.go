// Package apiserver serves the control plane's internal gRPC API.
package apiserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/steering"
	"github.com/katl-dev/orchestrator/controlplane/tracker"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

const githubTimeout = 10 * time.Second

// NewServer registers the API on a plaintext server for a Unix socket or
// a TCP listener behind the internal gateway. current is consulted on
// every call that passes authentication. If it reports an error, the call
// fails with Unavailable. leases returns the runner lease
// table once the controller has started.
func NewServer(maintainerToken string, runnerTokens map[string]string, current func() (*controlplane.Store, error), leases func() *controlplane.Leases, options ...Option) (*grpc.Server, error) {
	callers := make(map[[sha256.Size]byte]Caller, len(runnerTokens)+1)
	if !validToken(maintainerToken) {
		return nil, errors.New("invalid maintainer token")
	}
	callers[sha256.Sum256([]byte(maintainerToken))] = Caller{}

	for name, token := range runnerTokens {
		if name == "" {
			return nil, errors.New("runner name is empty")
		}
		if !validToken(token) {
			return nil, fmt.Errorf("invalid token for runner %q", name)
		}
		digest := sha256.Sum256([]byte(token))
		if _, exists := callers[digest]; exists {
			return nil, fmt.Errorf("token for runner %q is shared with another caller", name)
		}
		callers[digest] = Caller{RunnerName: name}
	}

	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(apitransport.MaxMessageSize),
		grpc.MaxSendMsgSize(apitransport.MaxMessageSize),
		grpc.ChainUnaryInterceptor(
			authenticator(callers).authenticate,
			authorize,
			func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				store, err := current()
				if err != nil {
					switch info.FullMethod {
					case apiv1.API_ReadDiff_FullMethodName, apiv1.API_SearchIssues_FullMethodName, apiv1.API_ReadIssue_FullMethodName:
						return nil, trackerError(ctx, err)
					}
					return nil, status.Errorf(codes.Unavailable, "store not in use: %v", err)
				}
				return handler(context.WithValue(ctx, storeKey{}, store), req)
			},
		),
	)
	svc := service{leases: leases}
	for _, option := range options {
		option(&svc)
	}
	apiv1.RegisterAPIServer(server, svc)
	return server, nil
}

// Caller identifies the principal authenticated by the API server.
type Caller struct {
	// RunnerName is empty for the maintainer.
	RunnerName string
}

type callerKey struct{}

// CallerFromContext returns the authenticated caller, if present.
func CallerFromContext(ctx context.Context) (Caller, bool) {
	caller, ok := ctx.Value(callerKey{}).(Caller)
	return caller, ok
}

func validToken(token string) bool {
	return token != "" && !strings.ContainsAny(token, " \t\r\n,")
}

// Index fixed-length digests so lookup avoids comparing secret token prefixes.
type authenticator map[[sha256.Size]byte]Caller

func (a authenticator) authenticate(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	values := metadata.ValueFromIncomingContext(ctx, "authorization")
	if len(values) == 1 {
		scheme, token, _ := strings.Cut(values[0], " ")
		if strings.EqualFold(scheme, "bearer") {
			if caller, ok := a[sha256.Sum256([]byte(strings.TrimLeft(token, " ")))]; ok {
				return handler(context.WithValue(ctx, callerKey{}, caller), req)
			}
		}
	}
	return nil, status.Error(codes.Unauthenticated, "invalid bearer credentials")
}

// runnerMethods are the only methods a runner token may call. Every other
// method is maintainer-only.
var runnerMethods = map[string]struct{}{
	apiv1.API_Ping_FullMethodName:         {},
	apiv1.API_Sync_FullMethodName:         {},
	apiv1.API_Upload_FullMethodName:       {},
	apiv1.API_ReadDiff_FullMethodName:     {},
	apiv1.API_SearchIssues_FullMethodName: {},
	apiv1.API_ReadIssue_FullMethodName:    {},
}

func authorize(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	caller, _ := CallerFromContext(ctx)
	if caller.RunnerName != "" {
		if _, allowed := runnerMethods[info.FullMethod]; !allowed {
			return nil, status.Error(codes.PermissionDenied, "method requires the maintainer token")
		}
	}
	return handler(ctx, req)
}

type storeKey struct{}

func storeFromContext(ctx context.Context) *controlplane.Store {
	return ctx.Value(storeKey{}).(*controlplane.Store)
}

type service struct {
	apiv1.UnimplementedAPIServer
	leases     func() *controlplane.Leases
	pushTokens func(context.Context) (string, time.Time, error)
	tracker    func() *tracker.Reader
	steering   func() *steering.Steering
	budget     func() *budget.Budget
	measures   *measures.Exporter
}

func (s service) runnerLease(ctx context.Context, method string) (string, *controlplane.Leases, error) {
	caller, _ := CallerFromContext(ctx)
	if caller.RunnerName == "" {
		return "", nil, status.Errorf(codes.PermissionDenied, "%s requires a runner token", method)
	}
	if s.leases != nil {
		if leases := s.leases(); leases != nil {
			return caller.RunnerName, leases, nil
		}
	}
	return "", nil, status.Error(codes.Unavailable, "leases are not ready")
}

func (service) Ping(ctx context.Context, _ *apiv1.PingRequest) (*apiv1.PingResponse, error) {
	caller, _ := CallerFromContext(ctx)
	return &apiv1.PingResponse{RunnerName: caller.RunnerName}, nil
}

// Option configures optional parts of the API server.
type Option func(*service)

// WithPushTokens supplies the runner App tokens that Sync hands to a runner
// that reports it has something to push. A server without it hands out none.
func WithPushTokens(mint func(context.Context) (token string, expires time.Time, err error)) Option {
	return func(s *service) { s.pushTokens = mint }
}
