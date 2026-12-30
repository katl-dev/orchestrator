package runnerclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	SearchIssues = "search_issues"
	ReadIssue    = "read_issue"
	ReadDiff     = "read_diff"
	trackerWait  = 30 * time.Second
)

// Deliberate duplication: kindling/internal/control/tracker/tracker.go declares the
// same tools and schemas. Share these declarations when Kindling launches
// attempts through this client.
type SearchArgs struct {
	Query string `json:"query" jsonschema:"words, identifiers or paths to look for"`
	State string `json:"state,omitempty" jsonschema:"open, closed or all (default all)"`
	Limit int32  `json:"limit,omitempty" jsonschema:"most results, default 10, at most 25"`
}

type ReadArgs struct {
	Number      int32 `json:"number" jsonschema:"issue or pull request number"`
	AllComments bool  `json:"all_comments,omitempty" jsonschema:"also return the earlier comments"`
	Reviews     bool  `json:"reviews,omitempty" jsonschema:"also return a pull request's reviews and review comments"`
}

type DiffArgs struct {
	Number  int32    `json:"number" jsonschema:"pull request number"`
	Paths   []string `json:"paths,omitempty" jsonschema:"repository-relative file paths, at most 20"`
	Content bool     `json:"content,omitempty" jsonschema:"return full file contents at the head, requires paths"`
}

// TrackerCall and TrackerReply are the one-request protocol on the attempt socket.
type TrackerCall struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

type TrackerReply struct {
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}

// Tracker serves the sandbox's tracker tools over stdio.
func Tracker(ctx context.Context, stdin io.ReadCloser, stdout, stderr io.Writer) int {
	transport := &mcp.IOTransport{Reader: stdin, Writer: writerOnly{stdout}, MaxLineLength: apitransport.MaxMessageSize}
	if err := trackerServer(sandboxlayout.ServicesSocket).Run(ctx, transport); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

type writerOnly struct{ io.Writer }

func (writerOnly) Close() error { return nil }

func trackerServer(socket string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: sandboxlayout.TrackerCommand, Version: "1"}, nil)
	addTrackerTool[SearchArgs](server, socket, SearchIssues,
		"Rank this repository's issues and pull requests by similarity to a query.")
	addTrackerTool[ReadArgs](server, socket, ReadIssue,
		"Read an issue or pull request: labels, blockers, body and latest comments. Set all_comments or reviews for the rest; the output names what it left out.")
	addTrackerTool[DiffArgs](server, socket, ReadDiff,
		"Read a pull request's changed files and patches. Set paths to filter patches, or set content with paths to read those files at the head.")
	return server
}

func addTrackerTool[Args any](server *mcp.Server, socket, name, description string) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        name,
		Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ Args) (*mcp.CallToolResult, any, error) {
		reply, err := callTracker(ctx, socket, TrackerCall{Tool: name, Arguments: req.Params.Arguments})
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: reply}}}, nil, nil
	})
}

func callTracker(ctx context.Context, socket string, call TrackerCall) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, trackerWait)
	defer cancel()
	// Dial per call so the MCP session can outlive the runner's listener.
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return "", fmt.Errorf("connect to tracker service: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := fmt.Fprintln(conn, sandboxlayout.TrackerCommand); err != nil {
		return "", fmt.Errorf("select tracker service: %w", err)
	}
	if err := json.NewEncoder(conn).Encode(call); err != nil {
		return "", fmt.Errorf("send tracker call: %w", err)
	}
	var reply TrackerReply
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", fmt.Errorf("read tracker reply: %w", err)
	}
	if reply.Error != "" {
		return "", errors.New(reply.Error)
	}
	return reply.Text, nil
}
