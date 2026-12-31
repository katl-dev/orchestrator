package tracker

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	refreshEvery  = time.Minute
	fullEvery     = time.Hour
	updateOverlap = time.Minute
	defaultLimit  = 10
	maxLimit      = 25
)

type corpus struct {
	issues              map[int]github.Issue
	prs                 map[int]github.PR
	issueWater, prWater time.Time
	// A full scan can miss an item that moves to an earlier page mid-scan.
	// The next catch-up covers the entire time spanned by that scan.
	fullStarted time.Time

	// Under the lock, itemsCatchUp identifies the applied catch-up and
	// preparedCatchUp identifies the one whose scorer is ready. Zero means
	// none. A search snapshots catchUpsBegun before taking the lock so it can
	// reuse a preparation from a catch-up that began while it was waiting.
	itemsCatchUp, preparedCatchUp uint64

	texts  map[int]issues.Text
	scorer *issues.Scorer
}

type SearchRequest struct {
	Query, State string
	Limit        int
}

// Run warms the tracker corpus and refreshes it periodically. Searches can
// continue to catch up using the previous full pass during an hourly scan.
func (r *Reader) Run(ctx context.Context, log *slog.Logger) {
	var nextFull time.Time
	for ctx.Err() == nil {
		start := time.Now()
		full := !start.Before(nextFull)
		if err := r.refresh(ctx, full, start); err != nil {
			if ctx.Err() == nil {
				log.WarnContext(ctx, "refresh tracker search", "error", err)
			}
		} else if full {
			nextFull = start.Add(fullEvery)
		}

		timer := time.NewTimer(time.Until(start.Add(refreshEvery)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r *Reader) lock(ctx context.Context) error {
	select {
	case r.access <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Reader) unlock() { <-r.access }

func (r *Reader) unlockAfterRefresh(refreshed bool) {
	r.unlock()
	if refreshed && r.corpusRefreshed != nil {
		r.corpusRefreshed()
	}
}

// Snapshot returns the issues and pull requests from the last corpus refresh.
// The returned issue and pull request values are read-only.
func (r *Reader) Snapshot(ctx context.Context) (map[int]github.Issue, map[int]github.PR, error) {
	if err := r.lock(ctx); err != nil {
		return nil, nil, err
	}
	defer r.unlock()
	if r.corpus.issues == nil {
		return nil, nil, ErrNotReady
	}
	return maps.Clone(r.corpus.issues), maps.Clone(r.corpus.prs), nil
}

type changes struct {
	issues              []github.Issue
	prs                 []github.PR
	issueWater, prWater time.Time
}

func (r *Reader) changed(ctx context.Context, issueSince, prSince time.Time) (changes, error) {
	issues, issueWater, err := r.client.ChangedIssues(ctx, issueSince)
	if err != nil {
		return changes{}, err
	}
	prs, prWater, err := r.client.ChangedPRs(ctx, prSince)
	if err != nil {
		return changes{}, err
	}
	return changes{issues: issues, prs: prs, issueWater: issueWater, prWater: prWater}, nil
}

func (r *Reader) refresh(ctx context.Context, full bool, start time.Time) error {
	var all changes
	if full {
		var err error
		all, err = r.changed(ctx, time.Time{}, time.Time{})
		if err != nil {
			return err
		}
	}
	if err := r.lock(ctx); err != nil {
		return err
	}
	refreshed := false
	defer func() { r.unlockAfterRefresh(refreshed) }()
	if full {
		r.corpus.issues = make(map[int]github.Issue, len(all.issues))
		r.corpus.prs = make(map[int]github.PR, len(all.prs))
		r.corpus.issueWater, r.corpus.prWater = time.Time{}, time.Time{}
		r.corpus.fullStarted = start
		r.corpus.apply(all)
		r.corpus.itemsCatchUp = 0
	} else if err := r.catchUp(ctx); err != nil {
		return err
	}
	refreshed = true
	return r.prepareScorer(ctx)
}

func (c *corpus) apply(batch changes) {
	for _, issue := range batch.issues {
		c.issues[issue.Number] = issue
	}
	for _, pr := range batch.prs {
		c.prs[pr.Number] = pr
	}
	if batch.issueWater.After(c.issueWater) {
		c.issueWater = batch.issueWater
	}
	if batch.prWater.After(c.prWater) {
		c.prWater = batch.prWater
	}
}

func (c *corpus) since(water time.Time) time.Time {
	if !c.fullStarted.IsZero() && (water.IsZero() || c.fullStarted.Before(water)) {
		water = c.fullStarted
	}
	if water.IsZero() {
		return water
	}
	return water.Add(-updateOverlap)
}

func (r *Reader) catchUp(ctx context.Context) error {
	c := &r.corpus
	if c.issues == nil {
		return ErrNotReady
	}
	number := r.catchUpsBegun.Add(1)
	batch, err := r.changed(ctx, c.since(c.issueWater), c.since(c.prWater))
	if err != nil {
		return err
	}
	c.apply(batch)
	c.itemsCatchUp = number
	c.fullStarted = time.Time{}
	return nil
}

func (r *Reader) prepareScorer(ctx context.Context) error {
	c := &r.corpus
	c.preparedCatchUp = 0
	// Read the admission label during preparation so it is also fresh for
	// searches that arrived before this catch-up began.
	cfg, _, configured := r.store.Target()
	if !configured {
		return nil
	}
	prs := make([]admission.ListedPR, 0, len(c.prs))
	for _, pr := range c.prs {
		_, recorded, err := r.recordedPR(ctx, pr.HeadRef, pr.Number, pr.IsCrossRepository)
		if err != nil {
			return err
		}
		prs = append(prs, admission.ListedPR{PR: pr, Title: recorded.Title, Body: recorded.Body})
	}
	admitted, err := r.admitter.ListedMaterial(ctx, c.issues, cfg.Work.ReadyLabel, prs)
	if err != nil {
		return err
	}
	texts := make(map[int]issues.Text, len(admitted))
	for number, material := range admitted {
		texts[number] = issues.Text{Title: material.Title.String(), Body: material.Body.String()}
	}
	scorer := c.scorer
	if scorer == nil || !maps.Equal(c.texts, texts) {
		scorer = issues.NewScorer(texts)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.texts, c.scorer = texts, scorer
	c.preparedCatchUp = c.itemsCatchUp
	return nil
}

func (r *Reader) SearchIssues(ctx context.Context, req SearchRequest) (string, error) {
	if strings.TrimSpace(req.Query) == "" {
		return "", fmt.Errorf("%w: query must not be blank", ErrBadRequest)
	}
	if req.State == "" {
		req.State = "all"
	}
	if req.State != "open" && req.State != "closed" && req.State != "all" {
		return "", fmt.Errorf("%w: state must be open, closed or all", ErrBadRequest)
	}
	if req.Limit <= 0 {
		req.Limit = defaultLimit
	}
	req.Limit = min(req.Limit, maxLimit)

	arrival := r.catchUpsBegun.Load()
	if err := r.lock(ctx); err != nil {
		return "", err
	}
	refreshed := false
	defer func() { r.unlockAfterRefresh(refreshed) }()
	_, _, configured := r.store.Target()
	// A successful background preparation is part of startup readiness.
	if !configured || r.corpus.scorer == nil {
		return "", ErrNotReady
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.corpus.preparedCatchUp <= arrival {
		if err := r.catchUp(ctx); err != nil {
			return "", err
		}
		refreshed = true
		if err := r.prepareScorer(ctx); err != nil {
			return "", err
		}
	}
	return r.corpus.rank(req), nil
}

func (c *corpus) rank(req SearchRequest) string {
	matches := c.scorer.Rank(issues.Text{Title: req.Query}, 0)
	var b strings.Builder
	remaining := answerRunes - noteRunes
	found := 0
	for _, m := range matches {
		if found == req.Limit {
			break
		}
		if m.Score <= 0 {
			continue
		}
		kind, state := "issue", strings.ToLower(c.issues[m.Number].State)
		if pr, ok := c.prs[m.Number]; ok {
			kind, state = "pull", strings.ToLower(pr.State)
		}
		switch req.State {
		case "open":
			if state != "open" {
				continue
			}
		case "closed":
			if state != "closed" && state != "merged" {
				continue
			}
		}
		line := fmt.Sprintf("#%d %s %s %.2f %s\n", m.Number, kind, state, m.Score, pathOnLine.Replace(c.texts[m.Number].Title))
		prefix, cut := cutRunes(line, remaining)
		b.WriteString(prefix)
		found++
		if cut {
			b.WriteString("\nSearch results cut to the output limit.\n")
			break
		}
		remaining -= utf8.RuneCountInString(prefix)
	}
	if found == 0 {
		b.WriteString("no matches\n")
	}
	fmt.Fprintf(&b, "%d withheld items were not searched.\n", len(c.issues)+len(c.prs)-len(c.texts))
	return b.String()
}
