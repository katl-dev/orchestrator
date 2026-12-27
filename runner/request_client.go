package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const requestService = "request"

// An object distinguishes byte arguments from the string arrays sent by older clients.
type requestArguments struct {
	Args [][]byte `json:"args"`
}

type requestReply struct {
	Text   string
	Final  bool
	Status int
}

// Request runs the sandbox's request client over its attempt service socket.
func Request(ctx context.Context, args []string, getenv func(string) string, output io.Writer) int {
	wait, err := time.ParseDuration(getenv(sandboxlayout.RequestWaitEnv))
	if err != nil || wait <= 0 {
		wait = (agent.Capabilities{}).RequestWait()
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	status, err := callRequest(ctx, sandboxlayout.ServicesSocket, args, output)
	if err != nil {
		_, _ = fmt.Fprintln(output, "request:", err)
	}
	return status
}

func callRequest(ctx context.Context, socket string, args []string, output io.Writer) (int, error) {
	var dial net.Dialer
	conn, err := dial.DialContext(ctx, "unix", socket)
	if err != nil {
		return 1, err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := fmt.Fprintln(conn, requestService); err != nil {
		return 1, err
	}
	// Encode the original bytes so the runner can refuse invalid UTF-8.
	rawArgs := make([][]byte, len(args))
	for i, arg := range args {
		rawArgs[i] = []byte(arg)
	}
	if err := json.NewEncoder(conn).Encode(requestArguments{Args: rawArgs}); err != nil {
		return 1, err
	}
	decoder := json.NewDecoder(conn)
	for {
		var reply requestReply
		if err := decoder.Decode(&reply); err != nil {
			return 1, err
		}
		if _, err := io.WriteString(output, reply.Text); err != nil {
			return 1, err
		}
		if reply.Final {
			return reply.Status, nil
		}
	}
}
