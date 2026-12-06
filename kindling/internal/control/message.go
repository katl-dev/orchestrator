package control

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// The message the implementer writes is the one that reaches the default
// branch. Each commit on an issue's branch carries the message for the whole
// change so far, so the head commit always holds the one to merge with, and a
// clean rebase carries it along unchanged.

// commitMessage renders the implementer's message for a commit on issue n's
// branch: its subject on one line, its body wrapped at 72 columns by fmt, and
// a reference to the issue.
func commitMessage(ctx context.Context, subject, body string, n int) (string, error) {
	subject = strings.Join(strings.Fields(subject), " ")
	var b strings.Builder
	b.WriteString(subject + "\n\n")
	if body = strings.TrimSpace(body); body != "" {
		cmd := proc.Command(ctx, "fmt", "--width=72")
		cmd.Stdin = strings.NewReader(body + "\n")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		wrapped, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("fmt: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		b.WriteString(strings.TrimSpace(string(wrapped)) + "\n\n")
	}
	fmt.Fprintf(&b, "Refs #%d\n", n)
	return b.String(), nil
}

// squashMessage turns the head commit's message into the title and message of
// the squash commit that merges pull request pr. The merge closes issue when
// closes is set; otherwise the message only refers to it.
func squashMessage(head string, issue, pr int, closes bool) (title, message string) {
	subject, body, _ := strings.Cut(strings.TrimSpace(head), "\n")
	body = strings.TrimSpace(body)
	body = strings.TrimSpace(strings.TrimSuffix(body, fmt.Sprintf("Refs #%d", issue)))
	ref := fmt.Sprintf("Refs #%d", issue)
	if closes {
		ref = fmt.Sprintf("Closes #%d", issue)
	}
	if body == "" {
		return fmt.Sprintf("%s (#%d)", subject, pr), ref
	}
	return fmt.Sprintf("%s (#%d)", subject, pr), body + "\n\n" + ref
}
