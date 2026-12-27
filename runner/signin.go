package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
	"google.golang.org/protobuf/proto"
)

const (
	credentialPush   = "push"
	credentialResult = "result"
)

type attemptSignIn struct {
	declared bool // distinguishes an empty declaration from an older attempt
	harness  agent.Harness
	needs    agent.SandboxNeeds
	binds    []sandbox.Bind
	values   map[string]struct{}
	err      error // failure to recover the declaration on adoption
}

func signInValues(harness agent.Harness, binds []sandbox.Bind, needs agent.SandboxNeeds) ([]string, error) {
	if len(needs.CredentialPaths) == 0 {
		return nil, nil
	}
	reader, ok := harness.(agent.SignInReader)
	if !ok {
		return nil, errors.New("adapter does not read its declared sign-in files")
	}
	var values []string
	for _, path := range needs.CredentialPaths {
		i := slices.IndexFunc(binds, func(bind sandbox.Bind) bool { return bind.Sandbox == filepath.Dir(path) })
		if i < 0 {
			return nil, errors.New("declared sign-in file has no mount")
		}
		contents, err := os.ReadFile(filepath.Join(binds[i].Host, filepath.Base(path)))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, errors.New("could not read a declared sign-in file")
		}
		secrets, err := reader.SignInSecrets(path, contents)
		if err != nil {
			// Parser errors can contain credential contents.
			return nil, errors.New("could not parse a declared sign-in file")
		}
		for _, value := range secrets {
			if len(value) >= 16 {
				values = append(values, value)
			}
		}
	}
	return values, nil
}

// read adds current values to the set kept for the entire attempt. The
// caller holds the runner mutex, which also guards counters and pending events.
func (s *attemptSignIn) read() error {
	if s.err != nil {
		return s.err
	}
	values, err := signInValues(s.harness, s.binds, s.needs)
	if err != nil {
		return err
	}
	if s.values == nil && len(values) != 0 {
		s.values = make(map[string]struct{}, len(values))
	}
	for _, value := range values {
		s.values[value] = struct{}{}
	}
	return nil
}

func (r *Runner) restoreSignIn(a *attempt, profile agent.Profile, harness agent.Harness) {
	s := &a.signIn
	s.harness = harness
	if !s.declared {
		// An attempt started by an older runner has no saved declaration.
		// Recreate the launch in isolation from any files the unit is using.
		if _, ok := harness.(agent.SignInReader); !ok {
			return
		}
		p, err := r.prepareRole(a.lease)
		if err == nil {
			p.launchDir, err = os.MkdirTemp(r.layout.root, ".signin-launch-")
		}
		if err == nil {
			defer func() { _ = os.RemoveAll(p.launchDir) }()
			err = r.prepareLaunch(p, "", nil)
		}
		if err != nil {
			s.err = errors.New("could not recover the sign-in declaration")
			return
		}
		s.needs = p.launch.Needs
	}
	binds, err := r.signInBinds(profile.Harness, s.needs)
	if err != nil {
		s.err = errors.New("could not recover the sign-in mounts")
		return
	}
	s.binds = binds
}

type signInPattern struct {
	text string
	form string
}

type match struct {
	form string
	line int
}

// patterns builds the forms once for a scan. An interior base64 substring is
// independent of the bytes before and after the value at its alignment.
func (s *attemptSignIn) patterns() ([]signInPattern, error) {
	if err := s.read(); err != nil {
		return nil, err
	}
	if len(s.values) == 0 {
		return nil, nil
	}
	var patterns []signInPattern
	seen := make(map[string]bool)
	add := func(text, form string) {
		if !seen[text] {
			patterns = append(patterns, signInPattern{text: text, form: form})
			seen[text] = true
		}
	}
	values := slices.Sorted(maps.Keys(s.values))
	for _, value := range values {
		add(value, "raw")
	}
	for _, value := range values {
		for _, encoding := range []struct {
			base *base64.Encoding
			form string
		}{{base64.StdEncoding, "base64"}, {base64.URLEncoding, "base64url"}} {
			for offset, start := range []int{0, 2, 3} {
				encoded := encoding.base.EncodeToString(append(make([]byte, offset), value...))
				end := (offset + len(value)) / 3 * 4
				add(encoded[start:end], encoding.form)
			}
		}
		add(url.QueryEscape(value), "percent-encoded")
		add(url.PathEscape(value), "percent-encoded")
	}
	slices.SortFunc(patterns, func(a, b signInPattern) int { return strings.Compare(a.text, b.text) })
	return patterns, nil
}

func scanText(patterns []signInPattern, data []byte) []match {
	var matches []match
	for _, pattern := range patterns {
		line := 1
		for rest := data; ; {
			i := bytes.Index(rest, []byte(pattern.text))
			if i < 0 {
				break
			}
			line += bytes.Count(rest[:i], []byte("\n"))
			matches = append(matches, match{form: pattern.form, line: line})
			end := i + len(pattern.text)
			line += bytes.Count(rest[i:end], []byte("\n"))
			rest = rest[end:]
		}
	}
	slices.SortStableFunc(matches, func(a, b match) int { return a.line - b.line })
	return matches
}

// scanJSON also checks the strings a recipient will decode from the payload.
func scanJSON(patterns []signInPattern, data []byte) []match {
	matches := scanText(patterns, data)
	if len(patterns) == 0 || !bytes.ContainsRune(data, '\\') {
		return matches
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	line := 1
	for {
		start := dec.InputOffset()
		token, err := dec.Token()
		if err != nil {
			return matches
		}
		encoded := data[start:dec.InputOffset()]
		if value, ok := token.(string); ok && bytes.ContainsRune(encoded, '\\') {
			// Count decoded matches only where escaping hid them from the
			// scan of the original bytes.
			seen := make(map[string]int)
			for _, m := range scanText(patterns, encoded) {
				seen[m.form]++
			}
			for _, m := range scanText(patterns, []byte(value)) {
				if seen[m.form] > 0 {
					seen[m.form]--
					continue
				}
				m.line = line + bytes.Count(encoded, []byte("\n"))
				matches = append(matches, m)
			}
		}
		line += bytes.Count(encoded, []byte("\n"))
	}
}

// recordSignInMatches runs with the runner mutex held.
func (r *Runner) recordSignInMatches(a *attempt, where, location string, matches []match) {
	for _, m := range matches {
		slog.Warn("model sign-in match", "attempt", a.lease.GetAttemptId(),
			"where", where, "location", location, "line", m.line, "form", m.form)
		r.credentialMatches[where]++
	}
}

// screenEvent preserves the sequence even when its payload cannot be sent.
func (r *Runner) screenEvent(a *attempt, kind agent.EventKind, data []byte) []byte {
	patterns, err := a.signIn.patterns()
	if err != nil {
		return fmt.Appendf(nil, `{"Kind":%q,"Redacted":"credential"}`, kind)
	}
	matches := scanJSON(patterns, data)
	if len(matches) == 0 {
		return data
	}
	r.recordSignInMatches(a, credentialResult, "event "+string(kind), matches)
	return fmt.Appendf(nil, `{"Kind":%q,"Redacted":"credential"}`, kind)
}

func (r *Runner) screenWorldCall(a *attempt, record recordedWorldCall, patterns []signInPattern, scanErr error) ([]byte, error) {
	call := record.call
	matches := scanJSON(patterns, record.data)
	// RawRequest is arbitrary bytes which the JSON encoder base64-encodes.
	matches = append(matches, scanJSON(patterns, call.RawRequest)...)
	if scanErr == nil && len(matches) == 0 {
		return record.data, nil
	}
	r.recordSignInMatches(a, credentialResult, fmt.Sprintf("world call %d", call.Number), matches)
	// Preserve only trusted call identity and kind so result citations still
	// resolve. The kind comes from the world's validated allowlist.
	return json.Marshal(apitransport.WorldCall{
		Number: call.Number, Attempt: a.lease.GetAttemptId(), Purpose: target.PurposeJourney,
		Kind: call.Kind, Refusal: "Call details withheld by the model sign-in check.",
	})
}

// screenResult runs with the runner mutex held. A false return means the
// sanitized failure may be sent, but the attempt has no publishable result.
func (r *Runner) screenResult(a *attempt, result *apiv1.AttemptResult) (*apiv1.AttemptResult, bool) {
	patterns, err := a.signIn.patterns()
	valid := err == nil
	if err != nil {
		slog.Warn("scan result for model sign-in", "attempt", a.lease.GetAttemptId(), "error", err)
	} else {
		for _, field := range []struct {
			name    string
			matches []match
		}{
			{"Body", scanJSON(patterns, result.GetBody())},
			{"Need", scanText(patterns, []byte(result.GetNeed()))},
			{"Session", scanText(patterns, []byte(result.GetSession()))},
			{"Verdict", scanText(patterns, []byte(result.GetVerdict()))},
			{"EnvironmentError", scanText(patterns, []byte(result.GetEnvironmentError()))},
			{"Gate.Report", scanJSON(patterns, result.GetGate().GetReport())},
			{"Gate.Error", scanText(patterns, []byte(result.GetGate().GetError()))},
		} {
			r.recordSignInMatches(a, credentialResult, field.name, field.matches)
			valid = valid && len(field.matches) == 0
		}
	}
	if valid {
		return result, true
	}
	clean := proto.CloneOf(result)
	clean.Outcome, clean.Body = string(measures.OutcomeFailed), nil
	clean.Need, clean.Verdict, clean.EnvironmentError, clean.Gate = "", "", "", nil
	clean.Session = ""
	return clean, false
}

func (r *Runner) screenRoundReport(a *attempt, round int64, outcome checkOutcome) checkOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	patterns, err := a.signIn.patterns()
	if err != nil {
		// Deliberate duplication: checkRound in delivery.go also renders a
		// credential scan error and hashes it for no_progress via the general
		// tool diagnostic path. Share a constructor if a third round scan
		// needs the same failure identity and report.
		diagnostic := err.Error()
		outcome.report = target.RenderError("credential scan", diagnostic)
		if outcome.commitErr == nil {
			outcome.failed = true
			outcome.commit = ""
			outcome.failure = roundFailure{
				operation:  "credential scan: scan failed",
				diagnostic: sha256.Sum256([]byte(diagnostic)),
			}
		}
		return outcome
	}
	matches := scanText(patterns, []byte(outcome.report))
	if len(matches) == 0 {
		return outcome
	}
	r.recordSignInMatches(a, credentialResult, fmt.Sprintf("round %d report", round), matches)
	var listing strings.Builder
	appendSignInMatches(&listing, outcome.operation+" report", matches)
	fmt.Fprintf(&listing, "The report of %s was withheld. Remove the model sign-in value from what it prints.", outcome.operation)
	outcome.report = target.RenderError("credential scan", listing.String())
	return outcome
}

func appendSignInMatches(listing *strings.Builder, location string, matches []match) {
	for _, m := range matches {
		fmt.Fprintf(listing, "%s:%d: contains the model sign-in (%s)\n", location, m.line, m.form)
	}
}

func (r *Runner) scanCandidate(ctx context.Context, a *attempt, candidate string) (string, error) {
	r.mu.Lock()
	patterns, err := a.signIn.patterns()
	r.mu.Unlock()
	if err != nil {
		return "", err
	}
	return r.scanCandidateObjects(ctx, a, candidate, patterns, func(path string, matches []match) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.recordSignInMatches(a, credentialPush, path, matches)
	})
}

func (r *Runner) scanCandidateObjects(ctx context.Context, a *attempt, candidate string, patterns []signInPattern, recordMatches func(string, []match)) (string, error) {
	if len(patterns) == 0 {
		return "", nil
	}

	git := []string{"--git-dir", r.layout.mirror()}
	diff, err := runGit(ctx, append(slices.Clone(git), "diff-tree", "-r", "--raw", "-z", "--no-renames", "--no-abbrev", "--no-commit-id",
		"--diff-filter=AMT", a.lease.GetStartHead(), candidate, "--")...)
	if err != nil {
		return "", errors.New("could not list candidate changes")
	}
	type object struct {
		path string
		kind string
	}
	objects := []object{{"commit message", "commit"}}
	var input strings.Builder
	fmt.Fprintln(&input, candidate)
	for diff != "" {
		header, tail, ok := strings.Cut(diff, "\x00")
		path, tail, hasPath := strings.Cut(tail, "\x00")
		fields := strings.Fields(header)
		if !ok || !hasPath || path == "" || len(fields) != 5 {
			return "", errors.New("invalid candidate change listing")
		}
		diff = tail
		if fields[1] == "160000" { // gitlink
			continue
		}
		fmt.Fprintln(&input, fields[3])
		objects = append(objects, object{path, "blob"})
	}
	batch, err := runGitRawInput(ctx, nil, strings.NewReader(input.String()), append(git, "cat-file", "--batch")...)
	if err != nil {
		return "", errors.New("could not read candidate objects")
	}

	var listing strings.Builder
	record := func(path string, matches []match) {
		recordMatches(path, matches)
		appendSignInMatches(&listing, path, matches)
	}
	for _, object := range objects {
		header, rest, ok := bytes.Cut(batch, []byte("\n"))
		fields := bytes.Fields(header)
		if !ok || len(fields) != 3 || string(fields[1]) != object.kind {
			return "", errors.New("invalid candidate object header")
		}
		size, err := strconv.Atoi(string(fields[2]))
		if err != nil || size < 0 || size >= len(rest) || rest[size] != '\n' {
			return "", errors.New("invalid candidate object size")
		}
		data := rest[:size]
		batch = rest[size+1:]
		path := object.path
		if object.kind == "commit" {
			var ok bool
			_, data, ok = bytes.Cut(data, []byte("\n\n"))
			if !ok {
				return "", errors.New("invalid candidate commit")
			}
		} else if matches := scanText(patterns, []byte(path)); len(matches) != 0 {
			path = "<redacted path>"
			record(path, matches)
		} else if strings.ContainsAny(path, "\n\r\t") {
			path = strconv.Quote(path)
		}
		if matches := scanText(patterns, data); len(matches) != 0 {
			record(path, matches)
		}
	}
	return listing.String(), nil
}
