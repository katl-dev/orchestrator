package apiserver

import (
	"context"
	"errors"
	"log/slog"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/tracker"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const readDiffTimeout = 10 * time.Second

// WithTracker supplies the reader once GitHub and head attribution are ready.
func WithTracker(reader func() *tracker.Reader) Option {
	return func(s *service) { s.tracker = reader }
}

func (s service) ReadDiff(ctx context.Context, req *apiv1.ReadDiffRequest) (*apiv1.ReadDiffResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, readDiffTimeout)
	defer cancel()

	runner, leases, err := s.runnerLease(ctx, "ReadDiff")
	if err != nil {
		return nil, err
	}
	id, generation := req.GetAttemptId(), req.GetGeneration()
	if id == "" || generation < 1 {
		return nil, status.Error(codes.InvalidArgument, "read_diff requires an attempt and generation")
	}
	attempt, err := leases.Live(ctx, runner, id, generation)
	if err != nil {
		return nil, readDiffError(ctx, err)
	}
	var reader *tracker.Reader
	if s.tracker != nil {
		reader = s.tracker()
	}
	if reader == nil {
		return nil, status.Error(codes.Unavailable, "tracker reader is not ready")
	}
	text, err := reader.ReadDiff(ctx, attempt, tracker.DiffRequest{
		Number: int(req.GetNumber()), Paths: req.GetPaths(), Content: req.GetContent(),
	})
	if err != nil {
		return nil, readDiffError(ctx, err)
	}
	if ctx.Err() != nil {
		return nil, readDiffError(ctx, ctx.Err())
	}
	return &apiv1.ReadDiffResponse{Text: text}, nil
}

func readDiffError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	switch {
	case errors.Is(err, context.Canceled):
		return status.FromContextError(context.Canceled).Err()
	case errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(context.DeadlineExceeded).Err()
	case errors.Is(err, controlplane.ErrNotHolder):
		return status.Error(codes.PermissionDenied, controlplane.ErrNotHolder.Error())
	case errors.Is(err, controlplane.ErrLeaseNotLive):
		return status.Error(codes.FailedPrecondition, controlplane.ErrLeaseNotLive.Error())
	case errors.Is(err, controlplane.ErrUnknownAttempt):
		return status.Error(codes.NotFound, controlplane.ErrUnknownAttempt.Error())
	case errors.Is(err, tracker.ErrUnknownPR):
		return status.Error(codes.NotFound, tracker.ErrUnknownPR.Error())
	case errors.Is(err, tracker.ErrBadRequest):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		slog.WarnContext(ctx, "read pull request material", "error", err)
		return status.Error(codes.Unavailable, "pull request material is unavailable")
	}
}
