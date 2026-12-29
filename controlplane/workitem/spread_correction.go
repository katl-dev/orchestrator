package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/review/spread"
)

type correctionState string

const (
	correctionOpen      correctionState = "open"
	correctionAwaiting  correctionState = "awaiting history" // Merged on GitHub, not yet in the observed branch.
	correctionFilling   correctionState = "filling"
	correctionCompared  correctionState = "compared"
	correctionMissing   correctionState = "missing evidence"
	correctionUnmatched correctionState = "closed without correction"
)

// trackedCorrection follows one finding from its standing issue to the
// comparison around the merges that corrected it.
//
// Deliberate duplication: SpreadCorrection in
// kindling/internal/control/correction.go tracks the same states with a
// synchronous local history. The comparison itself is shared in review/spread.
// Share the range rules when kindling reads history through pinned requests.
type trackedCorrection struct {
	Issue, SourcePR int
	Finding         *spreadread.PinnedFinding
	State           correctionState
	Detail          string `json:",omitempty"`
	PullRequests    []int  `json:",omitempty"`
	First, Last     string `json:",omitempty"` // The oldest and newest correcting merges.
	Have, Want      int    // Progress of the later window.

	Scan correctionScan

	Read    *spreadPages       `json:",omitempty"`
	Result  *spread.Comparison `json:",omitempty"`
	Settled time.Time
}

// correctionScan remembers what the last read of GitHub was based on, so the
// merges are read again only when the branch or the issue has changed.
type correctionScan struct {
	Head        string
	Updated     time.Time
	Unseen      []string  `json:",omitempty"` // Merge commits absent from the branch.
	UnseenHead  string    `json:",omitempty"`
	UnseenSince time.Time // When Unseen was first observed at UnseenHead.
	Earlier     []int     `json:",omitempty"` // Merges from before the finding.
}

func (c trackedCorrection) settled() bool {
	return c.State == correctionCompared || c.State == correctionMissing || c.State == correctionUnmatched
}

func (p *spreadPass) addCorrection(id string, c trackedCorrection) {
	if p.Corrections == nil {
		p.Corrections = make(map[string]trackedCorrection)
	}
	c.State = correctionOpen
	p.Corrections[id] = c
}

const headCorrectionPrefix = "spread-correction/"

// recordHeadCorrections hands the standing issues of a merged head to the
// spread pass, one row for each finding at the squash commit.
func (r reviewController) recordHeadCorrections(ctx context.Context, pr int, merge *spreadMerge) error {
	for _, id := range slices.Sorted(maps.Keys(merge.Active)) {
		citation := merge.Active[id]
		outcome := merge.Filed[citation.Round][citation.Candidate]
		if outcome.Issue == 0 {
			continue
		}
		data, err := json.Marshal(trackedCorrection{Issue: outcome.Issue, SourcePR: pr, Finding: merge.Findings[id]})
		if err != nil {
			return err
		}
		key := controlplane.Key{Kind: controlplane.Review, ID: fmt.Sprintf("%shead:%d:%s", headCorrectionPrefix, pr, id)}
		// The step detects a repeat after the filing has already settled.
		if _, err := r.store.Write(ctx, key, controlplane.Change{
			Step: "record", Phase: "recorded", Data: data, Cause: "bind a head finding to its standing issue",
		}); err != nil {
			return err
		}
	}
	r.store.Requeue(controlplane.SpreadKey)
	return nil
}

func (p *spreadPass) importHeadCorrections(ctx context.Context) error {
	keys, err := p.store.List(ctx, controlplane.Review)
	if err != nil {
		return err
	}
	for _, key := range keys {
		id, ok := strings.CutPrefix(key.ID, headCorrectionPrefix)
		if _, known := p.Corrections[id]; !ok || known {
			continue
		}
		row, err := p.store.Get(ctx, key)
		if err != nil {
			return err
		}
		var c trackedCorrection
		if err := json.Unmarshal(row.Data, &c); err != nil {
			return fmt.Errorf("decode %s: %w", key.ID, err)
		}
		p.addCorrection(id, c)
	}
	return nil
}

// followCorrections observes every unsettled correction and releases the keys
// of those that settled. One that fails to read keeps its keys covered.
func (p *spreadPass) followCorrections(ctx context.Context) error {
	errs := []error{p.importHeadCorrections(ctx)}
	for _, id := range slices.Sorted(maps.Keys(p.Corrections)) {
		c := p.Corrections[id]
		if c.settled() || len(p.Chain.Commits) == 0 {
			continue
		}
		if err := p.followCorrection(ctx, &c); err != nil {
			errs = append(errs, fmt.Errorf("follow spread correction #%d: %w", c.Issue, err))
		}
		if c.settled() {
			c.Settled = p.now()
			if c.Read != nil {
				p.leases.WithdrawReview(c.Read.ID())
				c.Read = nil
			}
		}
		p.Corrections[id] = c
	}
	for id, d := range p.Dispositions {
		if c, ok := p.Corrections[d.Correction]; ok && c.settled() {
			p.release(&d, c)
			p.Dispositions[id] = d
		}
	}
	return errors.Join(append(errs, p.save(ctx, "", ""))...)
}

// release ends the coverage of a settled correction. A close without a
// correction keeps the filed level under the revisit rule. After a correction
// the key starts afresh at the first end whose window excludes it, which the
// cursor may not have reached yet.
func (p *spreadPass) release(d *spreadDisposition, c trackedCorrection) {
	d.Correction = ""
	if c.State == correctionUnmatched {
		d.Judge(d.Judged, p.Settings, c.Detail)
		return
	}
	d.Disposition = spread.Disposition{}
	cursor, last := slices.Index(p.Chain.Commits, p.Cursor), slices.Index(p.Chain.Commits, c.Last)
	if cursor >= 0 && last >= 0 {
		d.RetryAfter = p.Sequence + max(0, cursor-last+p.cfg.Spread.Window)
	}
}

func (p *spreadPass) followCorrection(ctx context.Context, c *trackedCorrection) error {
	if c.Finding == nil {
		c.State, c.Detail = correctionMissing, "The original finding was not recorded."
		return nil
	}
	issue, err := p.issues.Issue(ctx, c.Issue)
	if errors.Is(err, github.ErrNotFound) {
		c.State, c.Detail = correctionMissing, "The standing issue is unavailable."
		return nil
	}
	if err != nil {
		return err
	}
	if issue.State != "CLOSED" {
		c.reset(p, correctionOpen, "")
		return nil
	}
	if p.cfg.Labels.Read(slices.Collect(maps.Keys(issue.Labels)), issue.Type).Kind == "design" {
		// A design merge corrects nothing by itself.
		c.reset(p, correctionOpen, "The design is closed. Its implementation has not been followed.")
		return nil
	}
	found := slices.Index(p.Chain.Commits, c.Finding.Revision)
	if found < 0 {
		if !p.deepen() {
			c.State, c.Detail = correctionMissing, "The finding's commit is not in the default branch's history."
		}
		return nil
	}
	if c.Scan.Head != p.Chain.Commits[0] || !c.Scan.Updated.Equal(issue.UpdatedAt) || len(c.Scan.Unseen) != 0 {
		if err := p.scanMerges(ctx, c, found); err != nil {
			return err
		}
		c.Scan.Head, c.Scan.Updated = p.Chain.Commits[0], issue.UpdatedAt
	}
	if c.settled() || c.State == correctionAwaiting {
		return nil
	}
	return p.compare(ctx, c, found)
}

// reset forgets a range that no longer applies, such as after a reopen.
func (c *trackedCorrection) reset(p *spreadPass, state correctionState, detail string) {
	if c.Read != nil {
		p.leases.WithdrawReview(c.Read.ID())
	}
	c.State, c.Detail = state, detail
	c.PullRequests, c.First, c.Last, c.Have, c.Want, c.Read = nil, "", "", 0, 0, nil
	if state == correctionOpen {
		c.Scan = correctionScan{}
	}
}

// scanMerges finds the merges into the default branch after the finding, from
// the issue's own branch and from pull requests linked as closing it.
func (p *spreadPass) scanMerges(ctx context.Context, c *trackedCorrection, found int) error {
	branch, err := p.source.DefaultBranch(ctx)
	if err != nil {
		return err
	}
	prs, err := p.source.BranchPullRequests(ctx, Branch(c.Issue))
	if err != nil {
		return err
	}
	linked, err := p.source.ClosingPullRequests(ctx, c.Issue)
	if err != nil && !errors.Is(err, github.ErrNotFound) {
		return err
	}
	merges := make(map[int]int) // Pull request to its position, counted back from the newest commit.
	unseen := make(map[string]bool)
	for _, pr := range slices.Concat(prs, linked) {
		if !pr.Merged || pr.BaseRef != branch || slices.Contains(c.Scan.Earlier, pr.Number) {
			continue
		}
		switch at := slices.Index(p.Chain.Commits, pr.MergeOID); {
		case at < 0:
			unseen[pr.MergeOID] = true
		case at < found:
			merges[pr.Number] = at
		default:
			c.Scan.Earlier = append(c.Scan.Earlier, pr.Number)
		}
	}
	first, last := c.First, c.Last
	if missing := slices.Sorted(maps.Keys(unseen)); len(missing) != 0 {
		p.awaitMerges(c, missing)
		return nil
	}
	c.Scan.Unseen, c.Scan.UnseenHead, c.Scan.UnseenSince = nil, "", time.Time{}
	if len(merges) == 0 {
		c.reset(p, correctionUnmatched, "The issue closed with no matching merge on the default branch.")
		return nil
	}
	c.PullRequests = slices.SortedFunc(maps.Keys(merges), func(a, b int) int {
		if merges[a] != merges[b] {
			return merges[b] - merges[a]
		}
		return a - b
	})
	c.First = p.Chain.Commits[merges[c.PullRequests[0]]]
	c.Last = p.Chain.Commits[merges[c.PullRequests[len(c.PullRequests)-1]]]
	c.State, c.Detail = correctionFilling, ""
	if c.Read != nil && (c.First != first || c.Last != last) {
		p.leases.WithdrawReview(c.Read.ID())
		c.Read = nil
	}
	return nil
}

// awaitMerges gives the branch observation time to reach merges that GitHub
// already reports. They are missing only once a later head still lacks them.
func (p *spreadPass) awaitMerges(c *trackedCorrection, unseen []string) {
	head := p.Chain.Commits[0]
	if !slices.Equal(c.Scan.Unseen, unseen) {
		c.Scan.Unseen, c.Scan.UnseenHead, c.Scan.UnseenSince = unseen, head, p.now()
	}
	scan := c.Scan
	c.reset(p, correctionAwaiting, "")
	c.Scan = scan
	if scan.UnseenHead == head || p.now().Before(scan.UnseenSince.Add(spreadReadWait)) || p.deepen() {
		return
	}
	c.State, c.Detail = correctionMissing, "A correcting merge is missing from the default branch's history."
}

// compare waits for a full window after the last merge, then measures the
// original finding there and just before the first merge at one set of settings.
func (p *spreadPass) compare(ctx context.Context, c *trackedCorrection, found int) error {
	chain, window := &p.Chain, p.cfg.Spread.Window
	first, last := slices.Index(chain.Commits, c.First), slices.Index(chain.Commits, c.Last)
	if !chain.full(first+1, window) {
		if !p.deepen() {
			c.reset(p, correctionMissing, "There is too little history before the correction.")
		}
		return nil
	}
	c.Have, c.Want = min(window, last), window
	if c.Have < c.Want {
		return nil
	}
	if c.Read == nil || !chain.contains(c.Read.End) || !chain.contains(c.Read.Base) {
		after := last - window
		read := p.request(spreadread.Comparison, chain.Commits[after])
		read.Base, read.Limit, read.Finding = chain.Commits[first+1], found-after+1, c.Finding
		if _, err := read.Encode(); err != nil {
			c.reset(p, correctionMissing, "The original finding cannot be compared: "+err.Error())
			return nil
		}
		c.Read = &read
	}
	var result spreadread.ComparisonResult
	done, err := p.read(ctx, c.Read, &result)
	c.Detail = c.Read.Problem
	if err != nil || !done {
		return err
	}
	changes := append(spreadChanges(result.Before), spreadChanges(result.After)...)
	if err := p.observeCosts(ctx, changes); err != nil {
		return err
	}
	joinComparisonCosts(&result.Comparison.Before, changes[:len(result.Before)], result.BeforeSupport)
	joinComparisonCosts(&result.Comparison.After, changes[len(result.Before):], result.AfterSupport)
	c.State, c.Detail, c.Result = correctionCompared, "", &result.Comparison
	return nil
}

// joinComparisonCosts fills in the costs, which the runner cannot see, for the
// changes that the runner counted in each cohort.
func joinComparisonCosts(side *spread.ComparisonSide, changes []spread.Change, support spreadread.ComparisonSupport) {
	window := spread.Window{Changes: changes}
	cost := func(support []int) spread.CohortCost {
		return window.CompareCost(spread.Signal{Support: support}).Support
	}
	whole := make([]int, len(changes))
	for i := range whole {
		whole[i] = i
	}
	side.Whole.Cost, side.Affected.Cost = cost(whole), cost(support.Affected)
	if side.MeasureCohort != nil {
		side.MeasureCohort.Cost = cost(support.Measure)
	}
	for i := range min(len(side.Names), len(support.Names)) {
		name, rows := &side.Names[i], support.Names[i]
		name.Support.Cost = cost(rows.Support)
		if name.Source != nil {
			name.Source.Cost = cost(rows.Source)
		}
		for j := range min(len(name.Parts), len(rows.Parts)) {
			name.Parts[j].Cost = cost(rows.Parts[j])
		}
	}
}
