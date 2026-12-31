// Package tracker reads admitted material from the target repository.
package tracker

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/queue"
)

const (
	maxPaths     = 20
	maxPathBytes = 4096
	indexBytes   = 512 << 10
	bodyRunes    = 60_000
	replyTime    = time.Second
)

var (
	ErrBadRequest  = errors.New("invalid tracker request")
	ErrUnknownItem = errors.New("tracker item not found")
	ErrNotReady    = errors.New("tracker is not ready")
)

// Records supplies the WorkItem text that tracker replies can use.
type Records interface {
	Plan(context.Context, int) (string, int64, error)
	PullRequest(context.Context, string, int) (int, queue.Text, error)
}

type materialAdmission interface {
	IssueMaterial(context.Context, int, string) (admission.Material, error)
	PRMaterial(context.Context, int, string, string) (admission.Material, error)
	ListedMaterial(context.Context, map[int]github.Issue, string, []admission.ListedPR) (map[int]admission.Material, error)
	HeadReadable(context.Context, string, string) (bool, error)
}

type Reader struct {
	client   *github.Client
	cache    *github.Cache
	admitter materialAdmission
	store    *controlplane.Store
	records  Records
	access   chan struct{}
	corpus   corpus

	corpusRefreshed func()
	catchUpsBegun   atomic.Uint64
}

// New accepts an optional enqueue callback for when a corpus refresh is visible.
func New(client *github.Client, cache *github.Cache, admitter materialAdmission, store *controlplane.Store, records Records, corpusRefreshed func()) *Reader {
	return &Reader{
		client:          client,
		cache:           cache,
		admitter:        admitter,
		store:           store,
		records:         records,
		access:          make(chan struct{}, 1),
		corpusRefreshed: corpusRefreshed,
	}
}

type DiffRequest struct {
	Number  int
	Paths   []string
	Content bool
}

// ReadDiff returns admitted material for an attempt whose lease was checked by
// the caller. The caller's deadline bounds the GitHub reads.
//
// Deliberate duplication: search, read, readDiff, formatDiff and readFiles in
// kindling/internal/control/tracker/tracker.go also rank tracker items and bound item and diff reads.
// Share them when Kindling can use this reader and its admission and comparison API.
func (r *Reader) ReadDiff(ctx context.Context, attempt controlplane.AttemptRecord, req DiffRequest) (string, error) {
	if err := validate(req); err != nil {
		return "", err
	}
	pr, err := r.cache.RefreshPR(ctx, req.Number)
	if err != nil {
		return "", itemError(err)
	}
	head := pr.HeadOID
	if req.Number == attempt.BriefPR {
		head = attempt.BriefPRHead
	}
	readable, err := r.admitter.HeadReadable(ctx, pr.HeadRef, head)
	if err != nil {
		return "", err
	}
	if !readable {
		return fmt.Sprintf("Diff of #%d at head %s withheld.\n", req.Number, head), nil
	}
	if req.Content {
		return r.readFiles(ctx, req.Number, head, req.Paths)
	}
	compared, err := r.client.CompareFiles(ctx, github.ComparisonBase(pr.BaseRef, pr.BaseOID), head)
	if err != nil {
		return "", err
	}
	return formatDiff(req.Number, head, compared, req.Paths), nil
}

func validate(req DiffRequest) error {
	switch {
	case req.Number < 1:
		return fmt.Errorf("%w: pull request number must be positive", ErrBadRequest)
	case req.Content && len(req.Paths) == 0:
		return fmt.Errorf("%w: content=true requires paths", ErrBadRequest)
	case len(req.Paths) > maxPaths:
		return fmt.Errorf("%w: want at most %d paths", ErrBadRequest, maxPaths)
	}
	for _, name := range req.Paths {
		if len(name) > maxPathBytes || name == "." || path.Clean(name) != name ||
			strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") ||
			slices.Contains(strings.Split(name, "/"), "..") {
			return fmt.Errorf("%w: paths must be clean repository-relative paths of at most %d bytes", ErrBadRequest, maxPathBytes)
		}
	}
	return nil
}

// Keep paths on a single line. Each input byte expands to at most two bytes,
// so even with notices for every requested path, a reply fits 1 MiB:
// 512 KiB of index, at most 240,000 bytes of body, and bounded path notices.
var pathOnLine = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\r", "\\r")

func formatDiff(number int, head string, compared github.ComparedFiles, paths []string) string {
	var text, index strings.Builder
	fmt.Fprintf(&text, "#%d head %s, %d changed files listed\n", number, head, len(compared.Files))
	if compared.Truncated {
		fmt.Fprintf(&text, "GitHub lists at most %d changed files and may have omitted others. Use content=true to read files at the head.\n", github.ComparisonFileLimit)
	}
	matched := make(map[string]bool, len(paths))
	body := boundedBody{remaining: bodyRunes}
	var omitted, indexOmitted int
	for _, file := range compared.Files {
		current := slices.Contains(paths, file.Filename)
		previous := file.PreviousFilename != "" && slices.Contains(paths, file.PreviousFilename)
		if len(paths) != 0 && !current && !previous {
			continue
		}
		if current {
			matched[file.Filename] = true
		}
		if previous {
			matched[file.PreviousFilename] = true
		}

		name := pathOnLine.Replace(file.Filename)
		line := fmt.Sprintf("%s %s +%d -%d", file.Status, name, file.Additions, file.Deletions)
		if file.PreviousFilename != "" {
			line += fmt.Sprintf(" (from %s)", pathOnLine.Replace(file.PreviousFilename))
		}
		switch {
		case file.Patch == "" && file.Status == "removed":
			line += " [no patch; file does not exist at the head]"
		case file.Patch == "":
			line += " [no patch; use content=true to read at the head]"
		default:
			written, cut := body.write("\n--- "+name+"\n", file.Patch)
			switch {
			case !written:
				line += " [patch omitted]"
				omitted++
			case cut:
				body.text.WriteString("\n[Patch cut to the output limit.]\n")
			}
		}
		if index.Len()+len(line)+1 <= indexBytes {
			fmt.Fprintln(&index, line)
		} else {
			indexOmitted++
		}
	}
	text.WriteString(index.String())
	if indexOmitted > 0 {
		fmt.Fprintf(&text, "Index cut to the output limit; %d files omitted from the index.\n", indexOmitted)
	}
	for _, name := range paths {
		if matched[name] {
			continue
		}
		if compared.Truncated {
			fmt.Fprintf(&text, "%s may have changed; read it with content=true\n", pathOnLine.Replace(name))
		} else {
			fmt.Fprintf(&text, "not changed: %s\n", pathOnLine.Replace(name))
		}
	}
	text.WriteString(body.text.String())
	if omitted > 0 {
		fmt.Fprintf(&text, "\nOmitted patches (%d). Call read_diff again with paths=[...] to read them.\n", omitted)
	}
	return text.String()
}

// boundedBody keeps whole blocks when they fit. The first block can be cut so
// requesting a single oversized patch or file still returns its start.
type boundedBody struct {
	text      strings.Builder
	remaining int
}

func (b *boundedBody) write(header, payload string) (written, cut bool) {
	if b.remaining == 0 {
		return false, false
	}
	block := header + payload + "\n"
	size := utf8.RuneCountInString(block)
	if size <= b.remaining {
		b.text.WriteString(block)
		b.remaining -= size
		return true, false
	}
	first := b.text.Len() == 0
	if first {
		prefix, _ := cutRunes(block, b.remaining)
		b.text.WriteString(prefix)
	}
	b.remaining = 0
	return first, first
}

func cutRunes(text string, limit int) (prefix string, cut bool) {
	count := 0
	for offset := range text {
		if count == limit {
			return text[:offset], true
		}
		count++
	}
	return text, false
}

func (r *Reader) readFiles(ctx context.Context, number int, head string, paths []string) (string, error) {
	var text strings.Builder
	fmt.Fprintf(&text, "#%d head %s\n", number, head)
	body := boundedBody{remaining: bodyRunes}
	fileCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		fileCtx, cancel = context.WithDeadline(ctx, deadline.Add(-replyTime))
		defer cancel()
	}
	for i, name := range paths {
		if body.remaining == 0 {
			noteUnread(&body.text, paths[i:], "output limit reached")
			break
		}
		var content string
		err := fileCtx.Err()
		if err == nil {
			content, err = r.client.FileAt(fileCtx, name, head)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) && fileCtx.Err() != nil {
			if i == 0 {
				return "", context.DeadlineExceeded
			}
			noteUnread(&body.text, paths[i:], "deadline approaching")
			break
		}
		label := pathOnLine.Replace(name)
		header := "--- " + label + "\n"
		switch err {
		case nil:
		case github.ErrFileMissing, github.ErrNotFile, github.ErrFileBinary, github.ErrFileTooLarge:
			header = ""
			content = label + ": " + err.Error()
		default:
			return "", err
		}
		written, cut := body.write(header, content)
		if !written {
			noteUnread(&body.text, paths[i:], "output limit reached")
			break
		}
		if cut {
			body.text.WriteString("\n[File content cut to the output limit.]\n")
		}
	}
	text.WriteString(body.text.String())
	return text.String(), nil
}

func noteUnread(text *strings.Builder, paths []string, reason string) {
	fmt.Fprintf(text, "\nOmitted file contents (%s):\n", reason)
	for _, name := range paths {
		fmt.Fprintln(text, pathOnLine.Replace(name))
	}
	text.WriteString("Call read_diff again with fewer paths and content=true to read them.\n")
}
