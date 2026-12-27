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

const trackerTimeout = 10 * time.Second

// WithTracker supplies the reader once GitHub and head attribution are ready.
func WithTracker(reader func() *tracker.Reader) Option {
	return func(s *service) { s.tracker = reader }
}

func (s service) ReadDiff(ctx context.Context, req *apiv1.ReadDiffRequest) (*apiv1.ReadDiffResponse, error) {
	text, err := s.readTracker(ctx, "ReadDiff", req, func(ctx context.Context, reader *tracker.Reader, attempt controlplane.AttemptRecord) (string, error) {
		return reader.ReadDiff(ctx, attempt, tracker.DiffRequest{
			Number: int(req.GetNumber()), Paths: req.GetPaths(), Content: req.GetContent(),
		})
	})
	if err != nil {
		return nil, err
	}
	return &apiv1.ReadDiffResponse{Text: text}, nil
}

func (s service) SearchIssues(ctx context.Context, req *apiv1.SearchIssuesRequest) (*apiv1.SearchIssuesResponse, error) {
	text, err := s.readTracker(ctx, "SearchIssues", req, func(ctx context.Context, reader *tracker.Reader, _ controlplane.AttemptRecord) (string, error) {
		return reader.SearchIssues(ctx, tracker.SearchRequest{
			Query: req.GetQuery(), State: req.GetState(), Limit: int(req.GetLimit()),
		})
	})
	if err != nil {
		return nil, err
	}
	return &apiv1.SearchIssuesResponse{Text: text}, nil
}

func (s service) ReadIssue(ctx context.Context, req *apiv1.ReadIssueRequest) (*apiv1.ReadIssueResponse, error) {
	text, err := s.readTracker(ctx, "ReadIssue", req, func(ctx context.Context, reader *tracker.Reader, _ controlplane.AttemptRecord) (string, error) {
		return reader.ReadIssue(ctx, tracker.IssueRequest{
			Number: int(req.GetNumber()), AllComments: req.GetAllComments(), Reviews: req.GetReviews(),
		})
	})
	if err != nil {
		return nil, err
	}
	return &apiv1.ReadIssueResponse{Text: text}, nil
}

type trackerLease interface {
	GetAttemptId() string
	GetGeneration() int64
}

func (s service) readTracker(ctx context.Context, method string, req trackerLease,
	read func(context.Context, *tracker.Reader, controlplane.AttemptRecord) (string, error),
) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, trackerTimeout)
	defer cancel()

	runner, leases, err := s.runnerLease(ctx, method)
	if err != nil {
		return "", err
	}
	id, generation := req.GetAttemptId(), req.GetGeneration()
	if id == "" || generation < 1 {
		return "", status.Error(codes.InvalidArgument, "tracker reads require an attempt and generation")
	}
	attempt, err := leases.Live(ctx, runner, id, generation)
	if err != nil {
		return "", trackerError(ctx, err)
	}
	var reader *tracker.Reader
	if s.tracker != nil {
		reader = s.tracker()
	}
	if reader == nil {
		return "", trackerError(ctx, tracker.ErrNotReady)
	}
	text, err := read(ctx, reader, attempt)
	if err != nil {
		return "", trackerError(ctx, err)
	}
	if ctx.Err() != nil {
		return "", trackerError(ctx, ctx.Err())
	}
	return text, nil
}

func trackerError(ctx context.Context, err error) error {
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
	case errors.Is(err, tracker.ErrUnknownItem):
		return status.Error(codes.NotFound, tracker.ErrUnknownItem.Error())
	case errors.Is(err, tracker.ErrNotReady):
		return status.Error(codes.Unavailable, tracker.ErrNotReady.Error())
	case errors.Is(err, tracker.ErrBadRequest):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		slog.WarnContext(ctx, "read tracker material", "error", err)
		return status.Error(codes.Unavailable, "tracker material is unavailable")
	}
}
