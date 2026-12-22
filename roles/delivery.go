package roles

import (
	"strings"

	"github.com/katl-dev/orchestrator/field"
)

// PullRequestMessage validates a stored, completed author result under c and returns
// the model-owned PR title and body. The caller adds its own reference and
// marker.
func (t *Template) PullRequestMessage(result []byte, c Context) (field.CommitMessage, error) {
	message, err := t.validateStored(result, c)
	if err == nil && message.Subject() == "" {
		err = &Invalid{Problems: []Problem{{Path: "status", Message: "expected a completed author result"}}}
	}
	return message, err
}

func pullRequestMessage(role string, doc document) (field.CommitMessage, error) {
	commit, _ := doc["commit"].(document)
	subject, _ := commit["subject"].(string)
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" {
		return field.CommitMessage{}, &Invalid{Problems: []Problem{{Path: "commit.subject", Message: "pull request title must not be blank"}}}
	}
	if trimmed != subject {
		return field.CommitMessage{}, &Invalid{Problems: []Problem{{Path: "commit.subject", Message: "pull request title must not have leading or trailing whitespace"}}}
	}
	body, _ := commit["body"].(string)
	path := "commit"
	if role == "implementer" || role == "investigator" {
		body, _ = doc["summary"].(string)
		path = "summary"
		if risks, _ := doc["risks"].([]any); len(risks) > 0 {
			body += "\n\nRisks:\n"
			for _, risk := range risks {
				body += "\n- " + risk.(string)
			}
			path = "summary/risks"
		}
	}
	message, err := field.NewCommitMessage(subject, body)
	if err != nil {
		return field.CommitMessage{}, &Invalid{Problems: []Problem{{Path: path, Message: err.Error()}}}
	}
	return message, nil
}
