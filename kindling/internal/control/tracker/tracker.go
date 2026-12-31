// Package tracker serves read-only tools over the target repository's issues
// and pull requests to the agents kindling runs, as an MCP server on loopback.
// Its tools are search_issues, read_issue and read_diff.
//
// The server sits outside the attempt's sandbox and reads GitHub with
// kindling's own sign-in, so an attempt holds no credential. It applies the
// same admission rule as briefs to everything it returns.
package tracker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	refreshEvery   = time.Minute
	defaultLimit   = 10
	maxLimit       = 25
	latestComments = 3
	commentBudget  = 16000
	diffBudget     = 60000
	maxPaths       = 20
)

// Source is the GitHub reads the tools need.
type Source interface {
	Items(ctx context.Context, since time.Time) ([]github.Issue, error)
	Comments(ctx context.Context, n int) ([]github.Comment, error)
	BlockedBy(ctx context.Context, n int) ([]github.Issue, error)
	Blocking(ctx context.Context, n int) ([]github.Issue, error)
	PR(ctx context.Context, n int) (*github.PR, error)
	PRFiles(ctx context.Context, n int) ([]github.PRFile, error)
	FileAt(ctx context.Context, path, ref string) (string, error)
	Reviews(ctx context.Context, n int) ([]github.Review, error)
	ReviewComments(ctx context.Context, n int) ([]github.ReviewComment, error)
}

// Server is a running tracker. Attempts reach it with URL and Token.
type Server struct {
	url   string
	token string
	http  *http.Server

	src Source
	// render is what a model may read of text by login, and false when the
	// text is withheld. Kindling owns the rule and its marker format.
	render func(login, text string) (string, bool)
	log    *slog.Logger

	mu        sync.Mutex // guards the corpus
	items     map[int]github.Issue
	scorer    *issues.Scorer
	refreshed time.Time // when the last refresh started
}

// Start listens on a random loopback port. render decides what of a text by a
// login may reach a model.
func Start(src Source, render func(login, text string) (string, bool), log *slog.Logger) (*Server, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{
		url:    "http://" + l.Addr().String() + "/mcp",
		token:  hex.EncodeToString(raw),
		src:    src,
		render: render,
		log:    log,
		items:  map[int]github.Issue{},
	}

	// Deliberate duplication: internal/runnerclient/tracker.go declares the
	// same tools and schemas. Share these declarations when Kindling launches
	// attempts through that client.
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "tracker", Version: "1"}, nil)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "search_issues",
		Description: "Rank this repository's issues and pull requests by similarity to a query.",
	}, s.search)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "read_issue",
		Description: "Read an issue or pull request: labels, blockers, body and latest comments. Set all_comments or reviews for the rest; the output names what it left out.",
	}, s.read)
	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "read_diff",
		Description: "Read a pull request's changed files and patches. Set paths to filter patches, or set content with paths to read those files at the head.",
	}, s.readDiff)

	mux := http.NewServeMux()
	mux.Handle("/mcp", s.authenticated(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, nil)))
	s.http = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := s.http.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("tracker", "err", err)
		}
	}()
	return s, nil
}

func (s *Server) URL() string   { return s.url }
func (s *Server) Token() string { return s.token }

func (s *Server) Close() error { return s.http.Close() }

// authenticated refuses every request that does not carry the process's token,
// since any local user can reach a loopback port.
func (s *Server) authenticated(next http.Handler) http.Handler {
	want := []byte("Bearer " + s.token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// load brings the corpus up to date: everything on the first call, then what
// changed since the last refresh, and no more than once per refreshEvery. A
// failed refresh keeps the corpus it has.
func (s *Server) load(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scorer != nil && time.Since(s.refreshed) < refreshEvery {
		return nil
	}

	started := time.Now()
	var since time.Time
	if !s.refreshed.IsZero() {
		since = s.refreshed.Add(-time.Minute) // overlap, so clock skew loses no update
	}
	changed, err := s.src.Items(ctx, since)
	if err != nil {
		if s.scorer != nil {
			s.log.Warn("tracker refresh", "err", err)
			return nil
		}
		return err
	}
	for _, i := range changed {
		s.items[i.Number] = i
	}
	s.refreshed = started

	if s.scorer == nil || len(changed) > 0 {
		corpus := make(map[int]issues.Text, len(s.items))
		for n, i := range s.items {
			corpus[n] = issues.Text{Title: i.Title, Body: i.Body}
		}
		s.scorer = issues.NewScorer(corpus)
	}
	return nil
}

type searchArgs struct {
	Query string `json:"query" jsonschema:"words, identifiers or paths to look for"`
	State string `json:"state,omitempty" jsonschema:"open, closed or all (default all)"`
	Limit int    `json:"limit,omitempty" jsonschema:"most results, default 10, at most 25"`
}

func (s *Server) search(ctx context.Context, _ *mcp.CallToolRequest, a searchArgs) (*mcp.CallToolResult, any, error) {
	if a.State == "" {
		a.State = "all"
	}
	if a.State != "open" && a.State != "closed" && a.State != "all" {
		return nil, nil, fmt.Errorf("state %q: want open, closed or all", a.State)
	}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	limit = min(limit, maxLimit)

	if err := s.load(ctx); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	matches := s.scorer.Rank(issues.Text{Title: a.Query}, 0)
	var b strings.Builder
	found := 0
	for _, m := range matches {
		if found == limit || m.Score <= 0 {
			break
		}
		i := s.items[m.Number]
		if a.State != "all" && i.State != a.State {
			continue
		}
		found++
		// Titles are written by anyone, so they are withheld like bodies.
		title := i.Title
		if _, ok := s.render(i.User.Login, i.Title); !ok {
			title = "(title by " + i.User.Login + " withheld)"
		}
		fmt.Fprintf(&b, "#%d %s %s %.2f %s\n", i.Number, Kind(i), State(i), m.Score, title)
	}
	s.mu.Unlock()
	if found == 0 {
		b.WriteString("no matches\n")
	}
	return text(b.String()), nil, nil
}

type readArgs struct {
	Number      int  `json:"number" jsonschema:"issue or pull request number"`
	AllComments bool `json:"all_comments,omitempty" jsonschema:"also return the earlier comments"`
	Reviews     bool `json:"reviews,omitempty" jsonschema:"also return a pull request's reviews and review comments"`
}

func (s *Server) item(ctx context.Context, number int) (github.Issue, error) {
	if err := s.load(ctx); err != nil {
		return github.Issue{}, err
	}
	s.mu.Lock()
	i, ok := s.items[number]
	s.mu.Unlock()
	if !ok {
		return github.Issue{}, fmt.Errorf("no issue or pull request #%d", number)
	}
	return i, nil
}

func (s *Server) read(ctx context.Context, _ *mcp.CallToolRequest, a readArgs) (*mcp.CallToolResult, any, error) {
	i, err := s.item(ctx, a.Number)
	if err != nil {
		return nil, nil, err
	}
	comments, err := s.src.Comments(ctx, a.Number)
	if err != nil {
		return nil, nil, err
	}
	blockedBy, err := s.src.BlockedBy(ctx, a.Number)
	if err != nil {
		return nil, nil, err
	}
	blocking, err := s.src.Blocking(ctx, a.Number)
	if err != nil {
		return nil, nil, err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s (%s, %s)\n", i.Number, s.visible(i.User.Login, i.Title, "title"), Kind(i), State(i))
	if len(i.Labels) > 0 {
		names := make([]string, len(i.Labels))
		for k, l := range i.Labels {
			names[k] = l.Name
		}
		fmt.Fprintf(&b, "labels: %s\n", strings.Join(names, ", "))
	}
	writeRefs(&b, "blocked by", blockedBy)
	writeRefs(&b, "blocks", blocking)
	if body, admitted := s.render(i.User.Login, i.Body); admitted && i.PullRequest == nil {
		fmt.Fprintf(&b, "body revision: %s\n", BodyRevision(body))
	}
	fmt.Fprintf(&b, "\n%s\n", s.visible(i.User.Login, i.Body, "body"))

	s.writeComments(&b, comments, a.AllComments)
	if i.PullRequest != nil {
		if err := s.writeReviews(ctx, &b, i, a.Reviews); err != nil {
			return nil, nil, err
		}
	}
	return text(b.String()), nil, nil
}

func (s *Server) writeComments(b *strings.Builder, comments []github.Comment, all bool) {
	limit := len(comments)
	if !all {
		limit = min(limit, latestComments)
	}
	bodies := make([]string, 0, limit)
	remaining := commentBudget
	for j := len(comments) - 1; j >= len(comments)-limit; j-- {
		c := comments[j]
		body := s.visible(c.User.Login, c.Body, "comment")
		size := utf8.RuneCountInString(body)
		if !all && len(bodies) > 0 && size > remaining {
			break
		}
		bodies = append(bodies, body)
		remaining -= size
	}

	omitted := len(comments) - len(bodies)
	for j, c := range comments[omitted:] {
		fmt.Fprintf(b, "\n--- %s, %s\n%s\n", c.User.Login, c.CreatedAt.UTC().Format(time.RFC3339), bodies[len(bodies)-1-j])
	}
	if omitted > 0 {
		fmt.Fprintf(b, "\nomitted: %d earlier comments of %d; call read_issue with all_comments=true to read them\n", omitted, len(comments))
	}
}

func (s *Server) writeReviews(ctx context.Context, b *strings.Builder, pr github.Issue, show bool) error {
	reviews, err := s.src.Reviews(ctx, pr.Number)
	if err != nil {
		return err
	}
	comments, err := s.src.ReviewComments(ctx, pr.Number)
	if err != nil {
		return err
	}
	if len(reviews)+len(comments) == 0 {
		return nil
	}
	if !show {
		fmt.Fprintf(b, "\nomitted: %d reviews and %d review comments; call read_issue with reviews=true to read them\n", len(reviews), len(comments))
		return nil
	}

	b.WriteString("\nreviews\n")
	for _, r := range reviews {
		fmt.Fprintf(b, "\n--- review by %s, %s, %s\n", r.User.Login, r.State, r.SubmittedAt.UTC().Format(time.RFC3339))
		if r.Body != "" {
			fmt.Fprintln(b, s.visible(r.User.Login, r.Body, "review"))
		}
	}
	// Review locations come from the pull request's change, so they follow
	// the same author admission rule as the diff.
	_, showLocations := s.render(pr.User.Login, "")
	for _, c := range comments {
		var location string
		if showLocations {
			location = " on " + c.Path
			if c.Line != nil {
				location += fmt.Sprintf(":%d", *c.Line)
			}
		}
		fmt.Fprintf(b, "\n--- review comment by %s%s, %s\n%s\n", c.User.Login, location, c.CreatedAt.UTC().Format(time.RFC3339), s.visible(c.User.Login, c.Body, "review comment"))
	}
	return nil
}

type diffArgs struct {
	Number  int      `json:"number" jsonschema:"pull request number"`
	Paths   []string `json:"paths,omitempty" jsonschema:"repository-relative file paths, at most 20"`
	Content bool     `json:"content,omitempty" jsonschema:"return full file contents at the head, requires paths"`
}

// Deliberate duplication: controlplane/tracker ranks tracker items and bounds
// item and diff reads too. Share them when Kindling can use the control plane
// reader and its admission and comparison API.
func (s *Server) readDiff(ctx context.Context, _ *mcp.CallToolRequest, a diffArgs) (*mcp.CallToolResult, any, error) {
	i, err := s.item(ctx, a.Number)
	if err != nil {
		return nil, nil, err
	}
	if i.PullRequest == nil {
		return nil, nil, fmt.Errorf("#%d is an issue, not a pull request", a.Number)
	}
	// Admit at the pull request boundary so patches and files preserve source
	// text that would be stripped as bookkeeping markers in a comment.
	if _, ok := s.render(i.User.Login, ""); !ok {
		return text(fmt.Sprintf("[diff of pull request by %s withheld]", i.User.Login)), nil, nil
	}

	if a.Content && len(a.Paths) == 0 {
		return nil, nil, errors.New("content=true requires paths")
	}
	if len(a.Paths) > maxPaths {
		return nil, nil, fmt.Errorf("want at most %d paths", maxPaths)
	}
	for _, path := range a.Paths {
		if path == "" || strings.HasPrefix(path, "/") || strings.ContainsAny(path, "\\\x00") || slices.Contains(strings.Split(path, "/"), "..") {
			return nil, nil, fmt.Errorf("invalid repository-relative path %q", path)
		}
	}

	pr, err := s.src.PR(ctx, a.Number)
	if err != nil {
		return nil, nil, err
	}
	if a.Content {
		return text(s.readFiles(ctx, pr.Head.SHA, a.Paths)), nil, nil
	}
	files, err := s.src.PRFiles(ctx, a.Number)
	if err != nil {
		return nil, nil, err
	}
	return text(formatDiff(a.Number, pr.Head.SHA, files, a.Paths)), nil, nil
}

func formatDiff(number int, head string, files []github.PRFile, paths []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d head %s, %d files changed\n", number, head, len(files))
	var selected []github.PRFile
	matched := make(map[string]bool, len(paths))
	for _, f := range files {
		fmt.Fprintf(&b, "%s %s +%d -%d", f.Status, f.Filename, f.Additions, f.Deletions)
		if f.PreviousFilename != "" {
			fmt.Fprintf(&b, " (from %s)", f.PreviousFilename)
		}
		b.WriteByte('\n')
		if len(paths) == 0 || slices.Contains(paths, f.Filename) {
			selected = append(selected, f)
			matched[f.Filename] = true
		}
	}
	if len(files) == 3000 {
		b.WriteString("GitHub lists at most 3000 changed files.\n")
	}

	remaining := diffBudget - utf8.RuneCountInString(b.String())
	for j, f := range selected {
		patch := f.Patch
		if patch == "" {
			patch = "(no patch: binary or too large; use content=true)"
		}
		block := fmt.Sprintf("\n--- %s\n%s\n", f.Filename, patch)
		size := utf8.RuneCountInString(block)
		if size > remaining {
			omitted := make([]string, 0, len(selected)-j)
			for _, file := range selected[j:] {
				omitted = append(omitted, file.Filename)
			}
			fmt.Fprintf(&b, "\nomitted: patches of %d files (%s); call read_diff with paths=[...] to read them\n", len(omitted), strings.Join(omitted, ", "))
			break
		}
		b.WriteString(block)
		remaining -= size
	}
	for _, path := range paths {
		if !matched[path] {
			fmt.Fprintf(&b, "not changed: %s\n", path)
		}
	}
	return b.String()
}

func (s *Server) readFiles(ctx context.Context, head string, paths []string) string {
	var b strings.Builder
	remaining := diffBudget
	for j, path := range paths {
		content, err := s.src.FileAt(ctx, path, head)
		if err != nil {
			content = fmt.Sprintf("error: %v", err)
		}
		block := fmt.Sprintf("--- %s at %s\n%s\n", path, head, content)
		size := utf8.RuneCountInString(block)
		if size > remaining {
			fmt.Fprintf(&b, "omitted: %s; call read_diff with fewer paths\n", strings.Join(paths[j:], ", "))
			break
		}
		b.WriteString(block)
		remaining -= size
	}
	return b.String()
}

// visible is what a model may read of text by login, or one line saying it was
// withheld.
func (s *Server) visible(login, body, what string) string {
	text, ok := s.render(login, body)
	if !ok {
		return fmt.Sprintf("[%s by %s withheld]", what, login)
	}
	return text
}

func writeRefs(b *strings.Builder, label string, refs []github.Issue) {
	if len(refs) == 0 {
		return
	}
	parts := make([]string, len(refs))
	for k, r := range refs {
		parts[k] = fmt.Sprintf("#%d", r.Number)
	}
	fmt.Fprintf(b, "%s: %s\n", label, strings.Join(parts, ", "))
}

func Kind(i github.Issue) string {
	if i.PullRequest != nil {
		return "pull"
	}
	return "issue"
}

func State(i github.Issue) string {
	if i.PullRequest != nil && i.PullRequest.MergedAt != nil {
		return "merged"
	}
	return i.State
}

// BodyRevision identifies the exact body visible to an attempt.
func BodyRevision(visibleBody string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(visibleBody)))
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}
