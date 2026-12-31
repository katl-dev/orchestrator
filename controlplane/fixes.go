package controlplane

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/internal/buildidentity"
)

// InstalledFix is operator-supplied evidence of inclusion in exact builds.
// A nil component list means unaffected; a non-nil empty list means affected
// but with no known corrected build. Neither the link nor a deadline proves inclusion.
type InstalledFix struct {
	Link         string
	Description  string
	ControlPlane []string
	Runner       []string
	Diagnoses    []string
	ExpectedBy   *time.Time
}

// ParseInstalledFixes reads the deployment's SETER_FIXES JSON array.
func ParseInstalledFixes(raw string) ([]InstalledFix, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &entries); err != nil || entries == nil {
		return nil, errors.New("expected a JSON array of fixes")
	}
	links := make(map[string]bool)
	diagnoses := make(map[string]string)
	var fixes []InstalledFix
	for i, entry := range entries {
		fix, err := parseInstalledFix(entry)
		if err != nil {
			return nil, fmt.Errorf("fix %d: %w", i+1, err)
		}
		if links[fix.Link] {
			return nil, fmt.Errorf("fix %d: duplicate link %q", i+1, fix.Link)
		}
		links[fix.Link] = true
		for _, id := range fix.Diagnoses {
			if previous, exists := diagnoses[id]; exists && previous != fix.Link {
				return nil, fmt.Errorf("diagnosis %q is associated with both %q and %q", id, previous, fix.Link)
			}
			diagnoses[id] = fix.Link
		}
		fixes = append(fixes, fix)
	}
	return fixes, nil
}

func parseInstalledFix(entry json.RawMessage) (InstalledFix, error) {
	var fix InstalledFix
	decoder := json.NewDecoder(bytes.NewReader(entry))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return fix, errors.New("expected a JSON object")
	}
	fields := map[string]any{
		"link":          &fix.Link,
		"description":   &fix.Description,
		"control_plane": &fix.ControlPlane,
		"runner":        &fix.Runner,
		"diagnoses":     &fix.Diagnoses,
		"expected_by":   &fix.ExpectedBy,
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return fix, err
		}
		name := token.(string) // Object keys are strings.
		dst, ok := fields[name]
		if !ok {
			return fix, fmt.Errorf("unknown or duplicate field %q", name)
		}
		delete(fields, name)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return fix, err
		}
		if bytes.Equal(value, []byte("null")) {
			return fix, fmt.Errorf("field %q must not be null", name)
		}
		if err := json.Unmarshal(value, dst); err != nil {
			return fix, fmt.Errorf("field %q: %w", name, err)
		}
	}
	link, err := url.Parse(fix.Link)
	if err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil || strings.ContainsFunc(fix.Link, unicode.IsSpace) {
		return fix, errors.New("link must be an absolute HTTPS URL without credentials or whitespace")
	}
	if strings.TrimSpace(fix.Description) == "" {
		return fix, errors.New("description must not be empty")
	}
	if fix.ControlPlane == nil && fix.Runner == nil {
		return fix, errors.New("at least one affected component is required")
	}
	for name, digests := range map[string][]string{"control_plane": fix.ControlPlane, "runner": fix.Runner} {
		for _, digest := range digests {
			if !buildidentity.Valid(digest) {
				return fix, fmt.Errorf("%s contains invalid executable digest %q", name, digest)
			}
		}
	}
	for _, id := range fix.Diagnoses {
		if id == "" || strings.ContainsFunc(id, unicode.IsSpace) {
			return fix, fmt.Errorf("invalid diagnosis ID %q", id)
		}
	}
	return fix, nil
}
