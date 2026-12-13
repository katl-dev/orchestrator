package runnerclient

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWorldClient(t *testing.T) {
	// Reject JSON strings that replace invalid UTF-8 and an upload that
	// never sends the completion marker before waiting for the reply.
	path := filepath.Join(t.TempDir(), "socket")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	args := []string{"operator", "probe", "", "invalid\xff", "$ a'b\nc"}
	input := "payload\x00\n"
	in, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if _, err := in.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		result <- func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			reader := bufio.NewReader(conn)
			service, err := reader.ReadString('\n')
			if err != nil || service != "world\n" {
				return fmt.Errorf("service = %q, %v", service, err)
			}
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return err
			}
			var raw [][]byte
			if err := json.Unmarshal(line, &raw); err != nil {
				return err
			}
			var got []string
			for _, arg := range raw {
				got = append(got, string(arg))
			}
			stdin, err := io.ReadAll(httputil.NewChunkedReader(reader))
			if err != nil || string(stdin) != input || !slices.Equal(args, got) {
				return fmt.Errorf("invocation = %q, input %q, err %v", got, stdin, err)
			}
			if _, err := fmt.Fprintln(conn, "call 7 deadline", time.Now().Add(5*time.Second).Format(time.RFC3339Nano)); err != nil {
				return err
			}
			return json.NewEncoder(conn).Encode(WorldReply{Output: []byte("out\x00\nstatus 3\n"), Status: 3})
		}()
	}()
	var stdout, stderr bytes.Buffer
	status := world(path, args, in, &stdout, &stderr, worldIOTimeout)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if status != 3 || stdout.String() != "call 7\nout\x00\nstatus 3\n" || stderr.Len() != 0 {
		t.Fatalf("status %d, stdout %q, stderr %q", status, stdout.String(), stderr.String())
	}
}

func TestWorldClientReadError(t *testing.T) {
	// Reading a directory fails. A socket EOF must carry no upload completion.
	path := filepath.Join(t.TempDir(), "socket")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	stdin, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()

	result := make(chan error, 1)
	go func() {
		result <- func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			reader := bufio.NewReader(conn)
			for range 2 {
				if _, err := reader.ReadString('\n'); err != nil {
					return err
				}
			}
			data, err := io.ReadAll(httputil.NewChunkedReader(reader))
			if len(data) != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("failed upload sent %q with error %v", data, err)
			}
			if _, err := fmt.Fprintln(conn, "call 1 deadline", time.Now().Add(5*time.Second).Format(time.RFC3339Nano)); err != nil {
				return err
			}
			return json.NewEncoder(conn).Encode(WorldReply{Status: 2})
		}()
	}()
	var stderr bytes.Buffer
	status := world(path, []string{"operator", "probe"}, stdin, io.Discard, &stderr, worldIOTimeout)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if status != 2 || !strings.Contains(stderr.String(), "is a directory") {
		t.Fatalf("status %d, stderr %q", status, stderr.String())
	}
}

func TestWorldClientSlowInput(t *testing.T) {
	// Reject starting socket deadlines while a pipe producer is still waiting.
	path := filepath.Join(t.TempDir(), "socket")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	stdin, producer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()

	const socketTimeout = 250 * time.Millisecond
	const payload = "output of an earlier command\n"
	result := make(chan error, 1)
	go func() {
		defer func() { _ = producer.Close() }()
		result <- func() error {
			if err := listener.SetDeadline(time.Now().Add(2 * socketTimeout)); err != nil {
				return err
			}
			conn, err := listener.AcceptUnix()
			if err == nil {
				_ = conn.Close()
				return errors.New("client connected before stdin was ready")
			}
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				return err
			}
			if _, err := fmt.Fprint(producer, payload); err != nil {
				return err
			}
			if err := producer.Close(); err != nil {
				return err
			}
			if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			conn, err = listener.AcceptUnix()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			reader := bufio.NewReader(conn)
			for range 2 {
				if _, err := reader.ReadString('\n'); err != nil {
					return err
				}
			}
			data, err := io.ReadAll(httputil.NewChunkedReader(reader))
			if err != nil || string(data) != payload {
				return fmt.Errorf("uploaded stdin = %q, error = %v", data, err)
			}
			if _, err := fmt.Fprintln(conn, "call 1 deadline", time.Now().Add(5*time.Second).Format(time.RFC3339Nano)); err != nil {
				return err
			}
			return json.NewEncoder(conn).Encode(WorldReply{Status: 0})
		}()
	}()
	var stderr bytes.Buffer
	status := world(path, []string{"operator", "probe"}, stdin, io.Discard, &stderr, socketTimeout)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if status != 0 || stderr.Len() != 0 {
		t.Fatalf("status %d, stderr %q", status, stderr.String())
	}
}

func TestWorldClientDeadline(t *testing.T) {
	// A runner can stall before acknowledging a request or after sending its
	// call number. Each read must time out even if the runner holds the socket.
	path := filepath.Join(t.TempDir(), "socket")
	for _, phase := range []string{"acknowledgement", "result", "slow result"} {
		t.Run(phase, func(t *testing.T) {
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			stdin, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stdin.Close() }()
			done := make(chan struct{})
			defer close(done)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				_, _ = io.Copy(io.Discard, conn)
				if phase == "result" {
					_, _ = fmt.Fprintln(conn, "call 1 deadline", time.Now().Add(50*time.Millisecond).Format(time.RFC3339Nano))
				}
				if phase == "slow result" {
					_, _ = fmt.Fprintln(conn, "call 1 deadline", time.Now().Add(5*time.Second).Format(time.RFC3339Nano))
					// The configured command wait can outlast the initial socket wait.
					time.Sleep(time.Second)
					_ = json.NewEncoder(conn).Encode(WorldReply{Status: 3})
					return
				}
				select {
				case <-done:
				case <-time.After(3 * time.Second):
				}
			}()
			var stdout, stderr bytes.Buffer
			status := world(path, []string{"operator", "probe"}, stdin, &stdout, &stderr, 250*time.Millisecond)
			if phase == "slow result" {
				if status != 3 || stdout.String() != "call 1\n" || stderr.Len() != 0 {
					t.Fatalf("slow call status %d, stdout %q, stderr %q", status, stdout.String(), stderr.String())
				}
				return
			}
			wantOutput := ""
			if phase == "result" {
				wantOutput = "call 1\n"
			}
			if status != 1 || stdout.String() != wantOutput || !strings.Contains(stderr.String(), "i/o timeout") {
				t.Fatalf("status %d, stdout %q, stderr %q", status, stdout.String(), stderr.String())
			}
		})
	}
}
