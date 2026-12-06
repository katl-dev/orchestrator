package control

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Init imports the repository's legacy comments. The manifest is the commit
// point: run refuses a partial import and init rebuilds it under the same lock.
func Init(ctx context.Context, cfg *config.Config, gh *github.Client) error {
	lock, err := lockState(cfg.StateDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()

	store := newIssueStore(cfg.StateDir)
	path := store.manifestPath()
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(store.issuesPath()); err != nil {
		return err
	}
	if err := os.MkdirAll(store.issuesPath(), 0o700); err != nil {
		return err
	}
	for _, dir := range []string{store.dir, cfg.StateDir} {
		if err := syncDirectory(dir); err != nil {
			return fmt.Errorf("sync %s: %w", dir, err)
		}
	}

	self, err := gh.Self(ctx)
	if err != nil {
		return err
	}
	issues, err := gh.OpenIssues(ctx, nil)
	if err != nil {
		return err
	}
	for _, i := range issues {
		if err := importIssue(ctx, gh, store, self, i.Number); err != nil {
			return fmt.Errorf("import issue #%d: %w", i.Number, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeStoreJSON(path, storeManifest{Repository: cfg.Repo, Version: storeVersion})
}

func legacyDisplay(destination int, marker string, c github.Comment) display {
	d := display{Destination: destination, Marker: marker, Body: stripMarkers(c.Body)}
	d.setAddress(c)
	return d
}

func legacyRecords[T any](comments []github.Comment, author, kind string, n int, key func(T, github.Comment) string) ([]displayRecord[T], error) {
	var records []displayRecord[T]
	var resultErr error
	trustedMarkers(comments, author, kind, func(token string, c github.Comment) {
		if resultErr != nil || strings.HasPrefix(token, "key:") {
			return
		}
		value, err := decodeMarker[T](token, c)
		if err != nil {
			resultErr = err
			return
		}
		d := legacyDisplay(n, keyMarker(kind, key(value, c)), c)
		records = append(records, displayRecord[T]{Value: value, Display: d})
	})
	return records, resultErr
}

func importIssue(ctx context.Context, gh *github.Client, store *issueStore, self string, n int) error {
	comments, err := gh.Comments(ctx, n)
	if err != nil {
		return err
	}
	var token string
	var source github.Comment
	trustedMarkers(comments, self, kindLedger, func(t string, c github.Comment) {
		token, source = t, c
	})
	if token == "" || strings.HasPrefix(token, "key:") {
		return nil
	}
	ledger, err := decodeMarker[Ledger](token, source)
	if err != nil {
		return err
	}
	ledgerDisplay := legacyDisplay(n, keyMarker(kindLedger, "ledger"), source)
	d := issueDocument{Ledger: ledger, LedgerDisplay: &ledgerDisplay}
	if d.Plans, err = legacyRecords(comments, self, kindPlan, n, func(p Plan, _ github.Comment) string {
		return timeKey(p.Started)
	}); err != nil {
		return err
	}
	if d.Drafts, err = legacyRecords(comments, self, kindDrafts, n, func(p attemptDrafts, _ github.Comment) string {
		return timeKey(p.Started)
	}); err != nil {
		return err
	}
	if d.Statements, err = legacyRecords(comments, self, kindStatement, n, func(st Statement, _ github.Comment) string {
		return timeKey(st.Raised)
	}); err != nil {
		return err
	}
	trustedMarkers(comments, self, kindBlocked, func(token string, c github.Comment) {
		display := legacyDisplay(n, markerPrefix(kindBlocked)+token+" -->", c)
		d.Blocked = &display
	})

	prs, err := gh.PRsForBranch(ctx, branchName(n))
	if err != nil {
		return err
	}
	for _, pr := range prs {
		p, err := importPR(ctx, gh, self, pr.Number)
		if err != nil {
			return fmt.Errorf("pull request #%d: %w", pr.Number, err)
		}
		d.editPR(pr.Number, func(records *pullRequestRecords) { *records = p })
	}
	return store.save(n, &d)
}

func importPR(ctx context.Context, gh *github.Client, self string, n int) (pullRequestRecords, error) {
	var p pullRequestRecords
	comments, err := gh.Comments(ctx, n)
	if err != nil {
		return p, err
	}
	p.Reviews, err = legacyRecords(comments, self, kindReview, n, func(_ Review, c github.Comment) string {
		return fmt.Sprintf("import-%d", c.ID)
	})
	if err != nil {
		return p, err
	}
	p.MergeRequests, err = legacyRecords(comments, self, kindReady, n, func(r ready, _ github.Comment) string {
		return r.key()
	})
	if err != nil {
		return p, err
	}
	trustedMarkers(comments, self, kindPRClose, func(token string, c github.Comment) {
		if err != nil || strings.HasPrefix(token, "key:") {
			return
		}
		var started time.Time
		started, err = decodeMarker[time.Time](token, c)
		if err == nil {
			d := legacyDisplay(n, markerPrefix(kindPRClose)+token+" -->", c)
			p.ReplanClosures = append(p.ReplanClosures, displayRecord[time.Time]{Value: started, Display: d})
		}
	})
	return p, err
}
