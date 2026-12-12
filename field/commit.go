package field

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// These errors identify the forbidden interpretations of a commit message.
var (
	ErrMention       = errors.New("commit message contains a mention")
	ErrClosing       = errors.New("commit message contains a closing keyword followed by a reference")
	ErrCrossRepo     = errors.New("commit message contains a cross-repository reference")
	ErrCommentOpener = errors.New("commit message contains an HTML comment opener")
	ErrSkipCI        = errors.New("commit message contains a CI-skip directive")
	ErrCoAuthor      = errors.New("commit message contains a co-author directive")
	ErrTrailer       = errors.New("commit message contains a trailer in its last paragraph")
)

var (
	skipCIRE  = regexp.MustCompile(`(?i)skip-checks|\[(?:skip ci|ci skip|no ci|skip actions|actions skip)\]`)
	trailerRE = regexp.MustCompile(`^[A-Za-z0-9-]+[ \t]*:`)
)

// CommitMessage holds a subject and body that can be used as plain text.
type CommitMessage struct {
	subject string
	body    string
}

func NewCommitMessage(subject, body string) (CommitMessage, error) {
	if err := validateText(subject, SubjectCap, SubjectCap, false); err != nil {
		return CommitMessage{}, fmt.Errorf("subject: %w", err)
	}
	if err := validateText(body, BodyCap, BodyCap, true); err != nil {
		return CommitMessage{}, fmt.Errorf("body: %w", err)
	}
	message := subject + "\n\n" + body
	switch {
	// A co-author directive can also contain a mention in its address.
	case strings.Contains(strings.ToLower(message), "co-authored-by"):
		return CommitMessage{}, ErrCoAuthor
	case skipCIRE.MatchString(message):
		return CommitMessage{}, ErrSkipCI
	case strings.Contains(message, commentOpener):
		return CommitMessage{}, ErrCommentOpener
	case HasClosingReference(message):
		return CommitMessage{}, ErrClosing
	case crossRepoRE.MatchString(message):
		return CommitMessage{}, ErrCrossRepo
	case mentionRE.MatchString(message):
		return CommitMessage{}, ErrMention
	case hasTrailer(body):
		return CommitMessage{}, ErrTrailer
	}
	return CommitMessage{subject: subject, body: body}, nil
}

func (m CommitMessage) Subject() string { return m.subject }
func (m CommitMessage) Body() string    { return m.body }

// Deliberate duplication: verifyDeliveryTrailers in runner/delivery.go also
// rejects worker-supplied trailers. This check validates the body without Git.
// Share a check if field validation can use Git on the assembled message.
func hasTrailer(body string) bool {
	lines := strings.Split(strings.TrimRight(body, " \t\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			break
		}
		if trailerRE.MatchString(lines[i]) {
			return true
		}
	}
	return false
}
