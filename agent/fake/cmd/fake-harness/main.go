package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/katl-dev/orchestrator/agent"
)

func main() {
	flag.Bool("web", false, "record whether the attempt gets web tools")
	flag.String("resume", "", "record the session being resumed")
	pauseAfter := flag.Int("pause-after", 0, "pause after processing this many lines")
	release := flag.String("release", "", "file whose existence releases playback")
	probe := flag.Bool("probe-usage", false, "respond to a plan usage probe")
	var tools toolPlayback
	flag.Func("tool-server", "JSON declaration of a stdio MCP server", func(value string) error {
		return json.Unmarshal([]byte(value), &tools.server)
	})
	var dirs []agent.Dir
	flag.Func("dir", "directory in access=path form, in script index order", func(value string) error {
		access, path, ok := strings.Cut(value, "=")
		if !ok {
			return errors.New("directory must be in access=path form")
		}
		dirs = append(dirs, agent.Dir{Access: agent.Access(access), Path: path})
		return nil
	})
	flag.Parse()

	input := bufio.NewReader(os.Stdin)
	if *probe {
		probeUsage(input)
		return
	}
	defer tools.close()
	for n := 0; ; n++ {
		if *release != "" && n == max(0, *pauseAfter) {
			waitForRelease(*release)
		}
		line, err := input.ReadBytes('\n')
		if len(line) != 0 {
			if stepErr := playLine(line, dirs, &tools); stepErr != nil {
				log.Fatalf("script line %d: %v", n+1, stepErr)
			}
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			log.Fatal(err)
		}
	}
}

func probeUsage(input *bufio.Reader) {
	line, err := input.ReadBytes('\n')
	if err != nil {
		return
	}
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, input)
		close(closed)
	}()
	select {
	case <-closed:
		return
	case <-time.After(100 * time.Millisecond):
		if _, err := os.Stdout.Write(line); err != nil {
			log.Fatal(err)
		}
	}
}

func waitForRelease(path string) {
	for {
		_, err := os.Stat(path)
		if err == nil {
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			log.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type fileStep struct {
	Dir      int
	Path     string
	Contents string
	Delete   bool
}

type toolStep struct {
	Name      string
	Arguments json.RawMessage
}

type toolPlayback struct {
	server  agent.ToolServer
	session *mcp.ClientSession
}

func (p *toolPlayback) close() {
	if p.session != nil {
		_ = p.session.Close()
	}
}

func (p *toolPlayback) play(step toolStep) error {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if p.session == nil {
		if len(p.server.Command) == 0 {
			return errors.New("tool step requires a declared server")
		}
		cmd := exec.Command(p.server.Command[0], p.server.Command[1:]...)
		cmd.Stderr = os.Stderr
		client := mcp.NewClient(&mcp.Implementation{Name: "fake-harness", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			return err
		}
		p.session = session
	}
	var tools []string
	for tool, err := range p.session.Tools(ctx, nil) {
		if err != nil {
			return err
		}
		tools = append(tools, tool.Name)
	}
	result, err := p.session.CallTool(ctx, &mcp.CallToolParams{Name: step.Name, Arguments: step.Arguments})
	if err != nil {
		return err
	}
	var output strings.Builder
	for _, content := range result.Content {
		text, ok := content.(*mcp.TextContent)
		if !ok {
			return fmt.Errorf("tool %q returned non-text content", step.Name)
		}
		output.WriteString(text.Text)
	}
	return json.NewEncoder(os.Stderr).Encode(struct {
		Tool  string
		Tools []string
		Text  string
		Error bool
	}{step.Name, tools, output.String(), result.IsError})
}

func playLine(line []byte, dirs []agent.Dir, tools *toolPlayback) error {
	var record struct {
		Kind string
		File *fileStep
		Tool *toolStep
	}
	decodeErr := json.Unmarshal(line, &record)
	switch record.Kind {
	case "file":
		if decodeErr != nil {
			return fmt.Errorf("decode file step: %w", decodeErr)
		}
		if record.File == nil {
			return errors.New("file step requires File")
		}
		return applyFile(*record.File, dirs)
	case "tool":
		if decodeErr != nil {
			return fmt.Errorf("decode tool step: %w", decodeErr)
		}
		if record.Tool == nil {
			return errors.New("tool step requires Tool")
		}
		return tools.play(*record.Tool)
	}
	// Playback leaves all other lines intact for the stream decoder.
	_, err := os.Stdout.Write(line)
	return err
}

func applyFile(step fileStep, dirs []agent.Dir) (err error) {
	if step.Dir < 0 || step.Dir >= len(dirs) {
		return fmt.Errorf("file directory index %d out of range", step.Dir)
	}
	dir := dirs[step.Dir]
	if dir.Access != agent.Write {
		return fmt.Errorf("file directory index %d is not writable", step.Dir)
	}
	if !filepath.IsLocal(step.Path) {
		return fmt.Errorf("file path %q is not local to the directory", step.Path)
	}
	root, err := os.OpenRoot(dir.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if parent, _ := filepath.Split(step.Path); parent != "" {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	// Replaying a step writes the same bytes or removes a path that may already be absent.
	if step.Delete {
		return root.RemoveAll(step.Path)
	}
	return root.WriteFile(step.Path, []byte(step.Contents), 0o644)
}
