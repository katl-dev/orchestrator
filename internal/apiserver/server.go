// Package apiserver serves the control plane's internal gRPC API.
package apiserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const maxMessageSize = 1 << 20

// NewServer registers Ping and returns a server ready for other API services
// to register. Serve it on a dedicated TCP listener behind the internal
// gateway, which terminates TLS.
func NewServer(maintainerToken string, runnerTokens map[string]string, ready func() error) (*grpc.Server, error) {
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
		grpc.MaxRecvMsgSize(maxMessageSize),
		grpc.MaxSendMsgSize(maxMessageSize),
		grpc.ChainUnaryInterceptor(
			authenticator(callers).authenticate,
			func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if err := ready(); err != nil {
					return nil, status.Errorf(codes.Unavailable, "store not in use: %v", err)
				}
				return handler(ctx, req)
			},
		),
	)
	apiv1.RegisterAPIServer(server, pingService{})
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

type pingService struct {
	apiv1.UnimplementedAPIServer
}

func (pingService) Ping(ctx context.Context, _ *apiv1.PingRequest) (*apiv1.PingResponse, error) {
	caller, _ := CallerFromContext(ctx)
	return &apiv1.PingResponse{RunnerName: caller.RunnerName}, nil
}
