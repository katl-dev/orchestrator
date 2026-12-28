package gitdiff

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrIncompleteHistory means the requested history was unavailable as a complete read.
var ErrIncompleteHistory = errors.New("incomplete first-parent history")

var objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// IsObjectID accepts Git's full hexadecimal SHA-1 and SHA-256 object IDs.
func IsObjectID(id string) bool { return objectID.MatchString(id) }

type FirstParentStep struct {
	Commit, Parent string
}

// RequireFullHistory rejects shallow boundaries before Git can treat them as roots.
func RequireFullHistory(git func(...string) ([]byte, error)) error {
	shallow, err := git("rev-parse", "--is-shallow-repository")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(shallow)) != "false" {
		return fmt.Errorf("%w: repository is shallow", ErrIncompleteHistory)
	}
	return nil
}

// FirstParents reads at most limit entries newest first. A root has no parent.
// If the final entry has a parent, another read can continue at that commit.
// RequireFullHistory before treating an absent parent as proof of a true root.
func FirstParents(git func(...string) ([]byte, error), end string, limit int) ([]FirstParentStep, error) {
	if limit < 1 {
		return nil, fmt.Errorf("invalid history limit %d", limit)
	}
	out, err := git("rev-list", "--first-parent", "--parents", "--max-count="+strconv.Itoa(limit), end)
	if err != nil {
		return nil, err
	}
	var steps []FirstParentStep
	next := end
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || next == "" || fields[0] != next || len(steps) == limit {
			return nil, fmt.Errorf("%w: broken chain at %s", ErrIncompleteHistory, next)
		}
		next = ""
		if len(fields) > 1 {
			next = fields[1]
		}
		steps = append(steps, FirstParentStep{Commit: fields[0], Parent: next})
	}
	if len(steps) < limit && next != "" {
		return nil, fmt.Errorf("%w: missing parent %s", ErrIncompleteHistory, next)
	}
	return steps, nil
}
