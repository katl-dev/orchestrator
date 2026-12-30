package window

import (
	"context"
	"path"
	"slices"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/review/spread"
)

// translation follows names over the steps since the saved cursor. The
// measured window usually holds them. A rewritten branch leaves every name
// unresolved, without a guess at its continuity.
func (r *Controller) translation(ctx context.Context, doc Document, end string, steps int, gap bool, paths config.Architecture, measured []spread.Change) (spread.Translation, error) {
	if gap {
		return spread.NewTranslation(end, nil), nil
	}
	if len(measured) < steps {
		var err error
		if measured, err = spread.ReadWindow(r.history.HistoryGit(ctx), end, steps, paths.Classify); err != nil {
			return spread.Translation{}, err
		}
	}
	changes := measured[len(measured)-steps:]
	if doc.CheckLegacyPaths && len(doc.Dispositions) != 0 {
		dirs, err := gitdiff.Inventory(r.history.HistoryGit(ctx), doc.Cursor)
		if err != nil {
			return spread.Translation{}, err
		}
		// Format 8 stored file paths without retiring them on deletion.
		// End paths absent at the cursor before following the actual moves.
		changes = slices.Clone(changes)
		first := &changes[0].Structure
		first.Deletions = slices.Clone(first.Deletions)
		checked := map[string]bool{}
		for _, d := range doc.Dispositions {
			for _, n := range d.Key.Names(doc.Cursor) {
				if n.Unit || n.State != spread.Live || checked[n.Path] {
					continue
				}
				checked[n.Path] = true
				if !slices.Contains(dirs[path.Dir(n.Path)], n.Path) {
					first.Deletions = append(first.Deletions, n.Path)
				}
			}
		}
	}
	return spread.NewTranslation(end, changes), nil
}
