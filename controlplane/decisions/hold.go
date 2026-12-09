package decisions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

const (
	holdPrefix = "hold/"
	holdPost   = "action-needed-hold"
)

type HoldCategory string

const HoldSpend HoldCategory = "spend"

type HoldState string

const (
	Held     HoldState = "held"
	Released HoldState = "released"
)

type HoldRequest struct {
	Number   int
	Category HoldCategory
	Cause    string
	What     string
}

type holdRecord struct {
	Request HoldRequest                   `json:"request"`
	Posts   map[string]github.KeyedCreate `json:"posts,omitempty"`
}

// Hold keeps an item held until the maintainer removes its action-needed label.
// The cause identifies one hold across requeues and restarts.
func (d *Decisions) Hold(ctx context.Context, r HoldRequest) (HoldState, time.Duration, error) {
	if r.Number <= 0 || r.Category != HoldSpend || strings.TrimSpace(r.Cause) == "" ||
		strings.Contains(r.Cause, "/") || strings.TrimSpace(r.What) == "" {
		return "", 0, errors.New("invalid hold request")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	key := controlplane.Key{Kind: controlplane.Decision, ID: fmt.Sprintf("%s%d/%s/%s", holdPrefix, r.Number, r.Category, r.Cause)}
	var record holdRecord
	row, err := d.load(ctx, key, &record)
	if err != nil {
		return Held, 0, err
	}
	if row.Revision == 0 {
		record.Request = r
		return Held, nextPass, d.write(ctx, key, row, "requested", "requested", "", &record)
	}

	finished, after, err := d.stepLabelGate(ctx, key, row, &record, &record.Posts,
		record.Request.Number, holdPost, "released", d.renderHold(record.Request))
	if finished {
		return Released, after, err
	}
	return Held, after, err
}

// stepLabelGate polls a maintainer gate after posting its statement and setting
// the label. Both effects are observed on retry through the keyed comment
// checkpoint and the label's set membership.
func (d *Decisions) stepLabelGate(ctx context.Context, key controlplane.Key, row controlplane.Resource, record any,
	posts *map[string]github.KeyedCreate, number int, kind, terminal, body string,
) (finished bool, after time.Duration, err error) {
	now := d.cfg.Now()
	if err := d.watchPosts(ctx, key, &row, record, posts, now, number, ""); err != nil {
		return false, 0, err
	}
	defer func() {
		if err == nil {
			after = watchRequeue(after, *posts, now)
		}
	}()

	switch row.Phase {
	case "requested":
		if (*posts)[kind].ObjectID == 0 {
			if after, err := d.post(ctx, key, &row, record, posts, now, number, kind, key.ID, body); after > 0 || err != nil {
				return false, after, err
			}
			return false, nextPass, nil
		}
		if err := d.ensureLabel(ctx, number); err != nil {
			return false, 0, err
		}
		return false, nextPass, d.write(ctx, key, row, "open", "action-needed label set", "", record)
	case "open":
		present, err := d.hasLabel(ctx, number)
		if err != nil {
			return false, 0, err
		}
		if present {
			return false, time.Minute, nil
		}
		if err := d.write(ctx, key, row, terminal, "label removed", "", record); err != nil {
			return false, 0, err
		}
		return true, 0, nil
	case terminal:
		return true, 0, nil
	default:
		return false, 0, fmt.Errorf("%s %q has unexpected phase %q", kind, key.ID, row.Phase)
	}
}
