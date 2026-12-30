package control

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// The message the implementer writes is the one that reaches the default
// branch. Each commit on an issue's branch carries the message for the whole
// change so far, so the head commit always holds the one to merge with, and a
// clean rebase carries it along unchanged.

// Deliberate duplication: commitDelivery in runner/delivery.go also appends
// a trailer paragraph to an implementer's message. Share assembly when both
// callers can use the same body wrapping and supply their own trailer.
//
// commitMessage renders the implementer's message for a commit on issue n's
// branch: its subject on one line, its body wrapped at 72 columns by fmt, and
// the trailer that names the issue.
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
	b.WriteString(issueTrailer(n) + "\n")
	return b.String(), nil
}

// issueTrailer names the issue that a kindling commit or pull request works on.
// "Kindling-Refs" names the source without a GitHub closing keyword. Kindling
// closes the issue after filing the drafts. Changes made by hand use their own
// issue references.
func issueTrailer(n int) string {
	return fmt.Sprintf("Kindling-Refs: #%d", n)
}

func splitCommitMessage(message string) (subject, body string) {
	subject, body, _ = strings.Cut(strings.TrimSpace(message), "\n")
	return subject, strings.TrimSpace(body)
}

// deliveryPRTitle is the pull request title for a head with this commit message.
// GitHub refuses a title over 256 characters, and not every author's subject is
// length-checked, so a longer one is cut.
func deliveryPRTitle(message string) string {
	subject, _ := splitCommitMessage(message)
	return issue.OneLine(subject, 256)
}

// squashMessage turns the head commit's message into the title and message of
// the squash commit that merges pull request pr, ending in the issue's trailer.
// A head may end in a plain "Refs #N" line instead, as kindling once wrote, and
// the trailer replaces that line too.
func squashMessage(head string, number, pr int) (title, message string) {
	subject, body := splitCommitMessage(head)
	ref := issueTrailer(number)
	body = strings.TrimSpace(strings.TrimSuffix(body, ref))
	body = strings.TrimSpace(strings.TrimSuffix(body, fmt.Sprintf("Refs #%d", number)))
	if body == "" {
		return fmt.Sprintf("%s (#%d)", subject, pr), ref
	}
	return fmt.Sprintf("%s (#%d)", subject, pr), body + "\n\n" + ref
}
