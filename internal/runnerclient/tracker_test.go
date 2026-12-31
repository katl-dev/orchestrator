package runnerclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/katl-dev/orchestrator/sandboxlayout"
)

// A server that dials at startup, holds a connection for its session, or
// returns structured content would fail the harness's tracker route.
func TestTrackerServer(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "services.sock")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	server, err := trackerServer(socket).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || tool.OutputSchema != nil {
			t.Errorf("tool %s is not declared as read-only with text output", tool.Name)
		}
	}
	slices.Sort(names)
	if want := []string{"read_diff", "read_issue", "search_issues"}; !slices.Equal(names, want) || list.NextCursor != "" {
		t.Fatalf("tools = %v, want %v", names, want)
	}

	call := func() *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      ReadDiff,
			Arguments: json.RawMessage(`{"number":42,"paths":["one.go"],"content":true}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	assertText := func(result *mcp.CallToolResult, want string, isError bool) {
		t.Helper()
		if result.IsError != isError || result.StructuredContent != nil || len(result.Content) != 1 {
			t.Fatalf("unexpected result: %+v", result)
		}
		got, ok := result.Content[0].(*mcp.TextContent)
		if !ok || !strings.Contains(got.Text, want) || !isError && got.Text != want {
			t.Fatalf("tool content = %+v, want %q", result.Content[0], want)
		}
	}
	assertText(call(), "connect to tracker service", true)

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	deadline, _ := ctx.Deadline()
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	const admitted = "at head 123\n<&> déjà vu\n[comment withheld]\n"
	for _, reply := range []TrackerReply{{Error: "Unavailable: tracker fixture"}, {Text: admitted}} {
		done := make(chan error, 1)
		go func() { done <- replyToTracker(listener, deadline, reply) }()
		result := call()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if reply.Error != "" {
			assertText(result, reply.Error, true)
		} else {
			assertText(result, reply.Text, false)
		}
	}
}

func replyToTracker(listener *net.UnixListener, deadline time.Time, reply TrackerReply) error {
	conn, err := listener.AcceptUnix()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	name, err := reader.ReadString('\n')
	if err != nil || name != sandboxlayout.TrackerCommand+"\n" {
		return fmt.Errorf("tracker service header = %q, %v", name, err)
	}
	var call TrackerCall
	if err := json.NewDecoder(reader).Decode(&call); err != nil {
		return err
	}
	var args DiffArgs
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return err
	}
	if call.Tool != ReadDiff || args.Number != 42 || !slices.Equal(args.Paths, []string{"one.go"}) || !args.Content {
		return fmt.Errorf("unexpected tracker call: %s %+v", call.Tool, args)
	}
	return json.NewEncoder(conn).Encode(reply)
}
