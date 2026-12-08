package issues

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/measures"
)

// NotWorked says why the orchestrator does not work a blocker.
// The empty value means the orchestrator works it.
type NotWorked string

const (
	NotWorkedSkipped      NotWorked = "skipped"
	NotWorkedActionNeeded NotWorked = "action-needed"
	NotWorkedNotAdmitted  NotWorked = "not-admitted"
	NotWorkedIdle         NotWorked = "blocks-nothing-selected"
)

// Blocker describes an open blocker of the issue.
type Blocker struct {
	Number    int
	Title     string // neutralised Markdown on one line
	Linked    string // neutralised Markdown explaining why the control loop linked it, empty otherwise
	NotWorked NotWorked
}

// Attempt is one row of the issue's attempts table.
type Attempt struct {
	Role    string
	Profile string
	Outcome measures.Outcome
	Need    string // kind of need for a stop, empty otherwise
	Link    string // HTTPS URL of the statement for a stop, empty otherwise
}

// Status is the derived state shown in an issue's status comment.
type Status struct {
	Prefix   string    // the orchestrator's tool prefix
	Key      string    // the step ID of the status comment's keyed record
	Blockers []Blocker // open blockers
	InCycle  bool
	Attempts []Attempt // oldest first
}

var needKind = regexp.MustCompile(`^[a-z][a-z-]*$`)

var statementLinkEscapes = strings.NewReplacer(`\`, `\\`, "(", `\(`, ")", `\)`, "|", `\|`)

// RenderStatus renders the issue's status comment and the marker that a repeat
// can use to find it.
func RenderStatus(s Status) (string, error) {
	if s.Prefix == "" || s.Key == "" {
		return "", fmt.Errorf("status marker requires a prefix and key")
	}

	var body strings.Builder
	body.WriteString("**Status.**\n\n")
	if len(s.Blockers) == 0 {
		body.WriteString("This issue waits on no open blocker.\n")
	} else {
		body.WriteString("This issue waits on these open blockers.\n\n")
	}
	blockers := slices.Clone(s.Blockers)
	slices.SortFunc(blockers, func(a, b Blocker) int {
		return cmp.Compare(a.Number, b.Number)
	})
	for _, blocker := range blockers {
		fmt.Fprintf(&body, "- #%d %s", blocker.Number, blocker.Title)
		switch blocker.NotWorked {
		case "":
		case NotWorkedSkipped:
			body.WriteString(" The orchestrator skips this blocker.")
		case NotWorkedActionNeeded:
			body.WriteString(" This blocker needs maintainer action before work resumes.")
		case NotWorkedNotAdmitted:
			body.WriteString(" This blocker has yet to be admitted.")
		case NotWorkedIdle:
			body.WriteString(" This spike or design issue blocks nothing selected.")
		default:
			return "", fmt.Errorf("blocker #%d has unknown reason %q", blocker.Number, blocker.NotWorked)
		}
		body.WriteByte('\n')
		if blocker.Linked != "" {
			body.WriteString("\n  The control loop linked it for this reason.\n")
			for _, line := range strings.Split(blocker.Linked, "\n") {
				fmt.Fprintf(&body, "  %s\n", line)
			}
		}
	}
	if s.InCycle {
		body.WriteString("\nThis issue is in a dependency cycle and waits until a link in the cycle is removed.\n")
	}

	body.WriteString("\n**Attempts.**\n\n")
	if len(s.Attempts) == 0 {
		body.WriteString("This issue has no attempts.\n")
	} else {
		body.WriteString("| Role | Profile | Outcome | Need |\n| --- | --- | --- | --- |\n")
	}
	for i, attempt := range s.Attempts {
		var need string
		switch attempt.Outcome {
		case measures.OutcomeDone, measures.OutcomeFailed:
			if attempt.Need != "" || attempt.Link != "" {
				return "", fmt.Errorf("attempt %d has a need or link with outcome %q", i+1, attempt.Outcome)
			}
		case measures.OutcomeStopped:
			if !needKind.MatchString(attempt.Need) {
				return "", fmt.Errorf("attempt %d has invalid need kind %q", i+1, attempt.Need)
			}
			link, err := url.Parse(attempt.Link)
			if err != nil || link.Scheme != "https" || link.Hostname() == "" || strings.ContainsFunc(attempt.Link, unicode.IsSpace) {
				return "", fmt.Errorf("attempt %d needs an absolute HTTPS link without whitespace", i+1)
			}
			need = fmt.Sprintf("`%s` [statement](%s)", attempt.Need, statementLinkEscapes.Replace(attempt.Link))
		default:
			return "", fmt.Errorf("attempt %d has unknown outcome %q", i+1, attempt.Outcome)
		}
		fmt.Fprintf(&body, "| %s | %s | %s | %s |\n", attempt.Role, attempt.Profile, attempt.Outcome, need)
	}

	body.WriteByte('\n')
	body.WriteString(marker(s.Prefix, "status", s.Key))
	return body.String(), nil
}

// marker encodes the format in docs/design/control-plane.md#repeated-github-writes.
// Other writers share this encoder, moving it to a common package when needed.
func marker(prefix, kind, key string) string {
	// The payload contains only an integer and a string, which always marshal.
	data, _ := json.Marshal(struct {
		Version int    `json:"version"`
		Key     string `json:"key"`
	}{Version: 1, Key: key})
	return "<!-- " + prefix + ":" + kind + " " + base64.StdEncoding.EncodeToString(data) + " -->"
}
