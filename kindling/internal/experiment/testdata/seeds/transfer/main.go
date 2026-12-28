package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

type transfer struct {
	Destination string
	Bytes       int64
	State       string
	Retries     int
}

type queue struct {
	path    string
	entries map[string]transfer
}

func openQueue(dir string) (*queue, error) {
	q := &queue{
		path:    filepath.Join(dir, "transfers.json"),
		entries: make(map[string]transfer),
	}
	data, err := os.ReadFile(q.path)
	if errors.Is(err, os.ErrNotExist) {
		return q, nil
	}
	if err != nil {
		return nil, err
	}
	return q, json.Unmarshal(data, &q.entries)
}

// Commands check the current entry before mutating it. Publish each transition
// in one rename so a later process sees the prior state or the entire update.
func (q *queue) save() error {
	file, err := os.CreateTemp(filepath.Dir(q.path), ".transfers-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(q.entries)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), q.path)
}

type command func(*queue, []string) (int, string, error)

var commands = map[string]command{"status": status}

func validToken(value string) bool {
	return value != "" && strings.IndexFunc(value, unicode.IsSpace) < 0
}

func status(q *queue, args []string) (int, string, error) {
	if len(args) != 1 || !validToken(args[0]) {
		return 2, "usage", nil
	}
	entry, exists := q.entries[args[0]]
	if !exists {
		return 0, "missing", nil
	}
	return 0, fmt.Sprintf("%s %s %d %d", entry.State, entry.Destination, entry.Bytes, entry.Retries), nil
}

func run(args []string) (int, string, error) {
	if len(args) < 2 || commands[args[1]] == nil {
		return 2, "usage", nil
	}
	q, err := openQueue(args[0])
	if err != nil {
		return 2, "", err
	}
	return commands[args[1]](q, args[2:])
}

func main() {
	code, output, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else {
		fmt.Println(output)
	}
	os.Exit(code)
}
