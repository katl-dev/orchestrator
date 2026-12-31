// Package runnerclient implements the sandbox-side clients of runner services.
package runnerclient

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httputil"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const worldIOTimeout = 10 * time.Second

// WorldInputLimit is the maximum stdin accepted by the world service.
const WorldInputLimit = 16 << 20

// WorldReply follows the call number line. Output is bytes so the reply can
// carry command output without changing its encoding.
type WorldReply struct {
	Output []byte
	Status int
}

// World sends the full invocation, then prints the number and the runner's reply.
func World(args []string, stdin *os.File, stdout, stderr io.Writer) int {
	return world(sandboxlayout.ServicesSocket, args, stdin, stdout, stderr, worldIOTimeout)
}

func world(path string, args []string, stdin *os.File, stdout, stderr io.Writer, ioTimeout time.Duration) int {
	// Collect stdin before starting socket deadlines so a pipeline can wait
	// for its producer. Keep one extra byte for the runner to detect overflow.
	input, inputErr := readWorldInput(stdin)
	complete := inputErr == nil && len(input) <= WorldInputLimit
	if inputErr != nil {
		_, _ = fmt.Fprintln(stderr, "world:", inputErr)
	}

	conn, err := net.DialTimeout("unix", path, ioTimeout)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "world:", err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	socket := conn.(*net.UnixConn)
	// Allow the runner to read the upload, look up the world, and acknowledge it.
	if err := socket.SetReadDeadline(time.Now().Add(3 * ioTimeout)); err != nil {
		_, _ = fmt.Fprintln(stderr, "world:", err)
		return 1
	}
	// Read refusals while the request is being written, in case the runner
	// has already stopped reading an over-limit request.
	uploaded := make(chan error, 1)
	go func() {
		uploaded <- writeWorldRequest(socket, args, input, complete, ioTimeout)
		_ = socket.CloseWrite()
	}()
	defer func() {
		select {
		case err := <-uploaded:
			if err != nil {
				_, _ = fmt.Fprintln(stderr, "world:", err)
			}
		default:
		}
	}()

	reader := bufio.NewReader(socket)
	first, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(first, "call ") {
		if first != "" {
			_, _ = fmt.Fprint(stderr, first)
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "world:", err)
		}
		return 1
	}
	header, deadlineText, ok := strings.Cut(strings.TrimSuffix(first, "\n"), " deadline ")
	deadline, err := time.Parse(time.RFC3339Nano, deadlineText)
	if !ok || err != nil {
		_, _ = fmt.Fprintln(stderr, "world: invalid reply deadline")
		return 1
	}
	_, _ = fmt.Fprintln(stdout, header)
	if err := socket.SetReadDeadline(deadline); err != nil {
		_, _ = fmt.Fprintln(stderr, "world:", err)
		return 1
	}
	var reply WorldReply
	if err := json.NewDecoder(reader).Decode(&reply); err != nil {
		_, _ = fmt.Fprintln(stderr, "world:", err)
		return 1
	}
	_, _ = stdout.Write(reply.Output)
	return reply.Status
}

func readWorldInput(stdin *os.File) ([]byte, error) {
	if _, err := unix.IoctlGetTermios(int(stdin.Fd()), unix.TCGETS); err == nil {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(stdin, WorldInputLimit+1))
}

func writeWorldRequest(socket *net.UnixConn, args []string, stdin []byte, complete bool, timeout time.Duration) error {
	if err := socket.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(socket, sandboxlayout.WorldCommand); err != nil {
		return err
	}
	rawArgs := make([][]byte, len(args))
	for i, arg := range args {
		rawArgs[i] = []byte(arg)
	}
	if err := json.NewEncoder(socket).Encode(rawArgs); err != nil {
		return err
	}
	// The closing chunk commits the upload. Missing data or a lost socket
	// leaves the upload incomplete, even if the peer reads a clean socket EOF.
	input := httputil.NewChunkedWriter(socket)
	if _, err := input.Write(stdin); err != nil || !complete {
		return err
	}
	return input.Close()
}
