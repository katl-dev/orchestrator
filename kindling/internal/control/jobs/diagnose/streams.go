package diagnose

import (
	"bytes"
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	maxStreams = 4
	streamCap  = 256 << 10
)

// streams returns the ends of the issue's latest attempt streams with
// their standard errors, by file name.
func (j *Job) streams(n int) (map[string]string, error) {
	dir := filepath.Join(j.dirs.IssueDir(n), "reports")
	streams, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	modified := map[string]time.Time{}
	for _, path := range streams {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		modified[path] = info.ModTime()
	}
	slices.SortFunc(streams, func(a, b string) int {
		return cmp.Or(modified[b].Compare(modified[a]), strings.Compare(a, b))
	})

	files := map[string]string{}
	for _, stream := range streams[:min(len(streams), maxStreams)] {
		for _, path := range []string{stream, strings.TrimSuffix(stream, ".jsonl") + ".stderr"} {
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if over := len(data) - streamCap; over > 0 {
				data = data[over:]
				// Start at a whole line, so each line of a stream still parses.
				if i := bytes.IndexByte(data, '\n'); i >= 0 {
					data = data[i+1:]
				}
			}
			if len(data) > 0 {
				files[filepath.Base(path)] = string(data)
			}
		}
	}
	return files, nil
}
