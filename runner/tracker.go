package runner

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/runnerclient"
)

func (r *Runner) serveTracker(ctx context.Context, caller Caller, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetReadDeadline(time.Now().Add(serviceHeaderTimeout)); err != nil {
		return
	}
	var call runnerclient.TrackerCall
	var text string
	err := json.NewDecoder(io.LimitReader(conn, apitransport.MaxMessageSize)).Decode(&call)
	if err != nil {
		err = status.Errorf(codes.InvalidArgument, "decode tracker call: %v", err)
	} else {
		text, err = r.readTracker(ctx, caller, call)
	}
	if conn.SetWriteDeadline(time.Now().Add(serviceHeaderTimeout)) != nil {
		return
	}
	reply := runnerclient.TrackerReply{Text: text}
	if err != nil {
		reply = runnerclient.TrackerReply{Error: status.Convert(err).String()}
	}
	_ = json.NewEncoder(conn).Encode(reply)
}

func (r *Runner) readTracker(ctx context.Context, caller Caller, call runnerclient.TrackerCall) (string, error) {
	ctx, cancel := r.apiContext(ctx)
	defer cancel()
	// Only the listener supplies lease identity. The call supplies tool arguments.
	switch call.Tool {
	case runnerclient.SearchIssues:
		var args runnerclient.SearchArgs
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return "", status.Errorf(codes.InvalidArgument, "decode search arguments: %v", err)
		}
		reply, err := r.cfg.Client.SearchIssues(ctx, &apiv1.SearchIssuesRequest{
			AttemptId:  caller.Attempt,
			Generation: caller.Generation,
			Query:      args.Query,
			State:      args.State,
			Limit:      args.Limit,
		})
		return reply.GetText(), err
	case runnerclient.ReadIssue:
		var args runnerclient.ReadArgs
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return "", status.Errorf(codes.InvalidArgument, "decode issue arguments: %v", err)
		}
		reply, err := r.cfg.Client.ReadIssue(ctx, &apiv1.ReadIssueRequest{
			AttemptId:   caller.Attempt,
			Generation:  caller.Generation,
			Number:      args.Number,
			AllComments: args.AllComments,
			Reviews:     args.Reviews,
		})
		return reply.GetText(), err
	case runnerclient.ReadDiff:
		var args runnerclient.DiffArgs
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return "", status.Errorf(codes.InvalidArgument, "decode diff arguments: %v", err)
		}
		reply, err := r.cfg.Client.ReadDiff(ctx, &apiv1.ReadDiffRequest{
			AttemptId:  caller.Attempt,
			Generation: caller.Generation,
			Number:     args.Number,
			Paths:      args.Paths,
			Content:    args.Content,
		})
		return reply.GetText(), err
	default:
		return "", status.Errorf(codes.InvalidArgument, "unknown tracker tool %q", call.Tool)
	}
}
