package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

const (
	correctionOpen      = "open"
	correctionFilling   = "filling"
	correctionMissing   = "missing evidence"
	correctionUnmatched = "closed without correction"
	correctionCompared  = "compared"
)

// SpreadCorrection is the persisted observation of one standing issue and
// original finding. A terminal comparison is written once for that binding.
type SpreadCorrection struct {
	Issue, SourcePR     int
	Finding             spread.Finding
	State, Detail       string
	Tasks, PullRequests []int
	First, Last         string
	Have, Want          int
	Result              *spread.Comparison
}

func (c SpreadCorrection) settled() bool {
	return c.State == correctionCompared || c.State == correctionUnmatched
}

// headCorrections reads only rows with spread cohorts. The filing record joins
// each original head finding to the actual issue, including intake matches.
func (s *issueStore) headCorrections() (map[string]SpreadCorrection, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.Query(`
		SELECT json_extract(document, '$.spread_merges'), json_extract(document, '$.filed')
		FROM issues WHERE json_type(document, '$.spread_merges') = 'object'
			AND json_type(document, '$.filed') = 'object'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	head := map[string]SpreadCorrection{}
	for rows.Next() {
		var mergesJSON, filedJSON string
		if err := rows.Scan(&mergesJSON, &filedJSON); err != nil {
			return nil, err
		}
		var merges map[int]spreadMerge
		var filed map[int]map[string]int
		if err := json.Unmarshal([]byte(mergesJSON), &merges); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(filedJSON), &filed); err != nil {
			return nil, err
		}
		for pr, merge := range merges {
			for key, cohort := range merge.Cohorts {
				issue := filed[pr][key]
				if issue == 0 {
					continue
				}
				for _, identity := range cohort {
					id := fmt.Sprintf("head:%d:%s:%s", pr, key, identity.ID)
					head[id] = SpreadCorrection{Issue: issue, SourcePR: pr, Finding: spread.Finding{
						Revision: merge.Revision, Key: identity.Key, Head: identity.Kind,
					}}
				}
			}
		}
	}
	return head, rows.Err()
}

type correctionRange struct {
	first, last   int // indices in newest-first default branch history
	state, detail string
	tasks, prs    []int
}

type correctionScan struct {
	s         *Kindling
	prs       []github.PR
	loaded    bool
	positions map[string]int
	issues    map[int]github.Issue
	merges    map[int][]github.PR
}

func (scan *correctionScan) mergedPRs(ctx context.Context) ([]github.PR, error) {
	if !scan.loaded {
		prs, err := scan.s.gh.MergedPRs(ctx)
		if err != nil {
			return nil, err
		}
		scan.prs, scan.loaded = prs, true
	}
	return scan.prs, nil
}

func (scan *correctionScan) issue(ctx context.Context, n int) (github.Issue, error) {
	if i, ok := scan.issues[n]; ok {
		return i, nil
	}
	i, err := scan.s.gh.Issue(ctx, n)
	if github.IsNotFound(err) {
		err = nil
	}
	if err == nil {
		scan.issues[n] = i
	}
	return i, err
}

func (scan *correctionScan) mergedWork(ctx context.Context, n int) ([]github.PR, error) {
	if prs, ok := scan.merges[n]; ok {
		return prs, nil
	}
	linked, err := scan.s.closingPRs(ctx, n)
	if err != nil {
		return nil, err
	}
	prs := append([]github.PR(nil), linked...)
	merged, err := scan.mergedPRs(ctx)
	if err != nil {
		return nil, err
	}
	for _, pr := range merged {
		if issue, ok := prIssue(pr, scan.s.gh.Repo); ok && issue == n {
			if pr.MergeCommitSHA == "" {
				detail, err := scan.s.gh.PR(ctx, pr.Number)
				if github.IsNotFound(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if !detail.Merged {
					continue
				}
				pr = *detail
			}
			prs = append(prs, pr)
		}
	}
	scan.merges[n] = prs
	return prs, nil
}

func (scan *correctionScan) defaultMerge(prs []github.PR) (int, github.PR) {
	at := -1
	var latest github.PR
	for _, pr := range prs {
		if i, ok := scan.positions[pr.MergeCommitSHA]; ok && (at < 0 || i < at) {
			at, latest = i, pr
		}
	}
	return at, latest
}

func (scan *correctionScan) rangeFor(ctx context.Context, n int) (correctionRange, error) {
	result := correctionRange{first: -1, last: -1}
	i, err := scan.issue(ctx, n)
	if err != nil {
		return result, err
	}
	if i.Number == 0 {
		result.state, result.detail = correctionMissing, "standing issue unavailable"
		return result, nil
	}
	if i.State != "closed" {
		result.state = correctionOpen
		return result, nil
	}
	prs, err := scan.mergedWork(ctx, n)
	if err != nil {
		return result, err
	}
	at, pr := scan.defaultMerge(prs)
	doc, err := scan.s.store.load(n)
	if err != nil {
		return result, err
	}
	if doc.Ledger.lastDesigned() == nil && !i.HasLabel(scan.s.config().Issues.DesignLabel) {
		if at < 0 {
			result.state, result.detail = correctionUnmatched, "no matching merge on the default branch"
		} else {
			result.first, result.last, result.prs = at, at, []int{pr.Number}
		}
		return result, nil
	}

	// Use the same authored draft set as filing, and resolve each origin key
	// via the design's filing record so matched tasks count as implementation.
	drafts := doc.draftsInForce()
	if at >= 0 {
		if merged, _, _ := doc.mergedAuthorDrafts(pr.Head.SHA, config.RoleDesigner); merged != nil {
			drafts = merged
		}
	}
	missing := drafts == nil
	if drafts != nil {
		for _, d := range drafts.Drafts {
			if d.Kind != draftTask {
				continue
			}
			if task := doc.Filed[n][d.originKey()]; task != 0 {
				result.tasks = append(result.tasks, task)
			} else {
				missing = true
			}
		}
	}
	slices.Sort(result.tasks)
	result.tasks = slices.Compact(result.tasks)
	for _, task := range result.tasks {
		issue, err := scan.issue(ctx, task)
		if err != nil {
			return result, err
		}
		if issue.Number == 0 {
			missing = true
			continue
		}
		if issue.State != "closed" {
			result.state, result.detail = correctionOpen, "implementation tasks still open"
			continue
		}
		prs, err := scan.mergedWork(ctx, task)
		if err != nil {
			return result, err
		}
		at, pr := scan.defaultMerge(prs)
		if at < 0 {
			missing = true
			continue
		}
		result.first = max(result.first, at)
		if result.last < 0 {
			result.last = at
		} else {
			result.last = min(result.last, at)
		}
		result.prs = append(result.prs, pr.Number)
	}
	if result.state == "" && (missing || len(result.tasks) == 0) {
		result.state, result.detail = correctionUnmatched, "missing implementation"
		if result.first >= 0 {
			result.detail = "partial implementation"
		}
	}
	return result, nil
}

func windowCorrectionID(end, key string) string { return "window:" + end + ":" + key }

func (s *Kindling) scanCorrections(ctx context.Context, doc *spreadDocument, history []string, end string, settings spread.Settings, paths config.Architecture) error {
	head, err := s.store.headCorrections()
	if err != nil {
		return err
	}
	if doc.Corrections == nil {
		doc.Corrections = map[string]SpreadCorrection{}
	}
	for id, record := range head {
		if _, exists := doc.Corrections[id]; !exists {
			doc.Corrections[id] = record
		}
	}
	if !doc.ImportedWindowCorrections {
		if err := s.importWindowCorrections(ctx, doc, history, paths); err != nil {
			return err
		}
		doc.ImportedWindowCorrections = true
	}
	return s.observeCorrections(ctx, doc, history, end, settings, paths)
}

func (s *Kindling) importWindowCorrections(ctx context.Context, doc *spreadDocument, history []string, paths config.Architecture) error {
	// Older rows already hold the original summary, answers and binding keys.
	// Recover their pinned identities on reconciliation, never on status reads.
	legacy := map[int][]string{}
	for end, summary := range doc.Summaries {
		for _, answer := range summary.Answers {
			n := doc.Filed[spreadReviewKey(answer, end)]
			if n == 0 {
				continue
			}
			for _, citation := range answer.Candidates {
				id := windowCorrectionID(end, citation.Candidate)
				if _, ok := doc.Corrections[id]; !ok {
					for _, signal := range summary.Selected {
						if windowKey(signal.Key) == citation.Candidate {
							f, ok := summary.Findings[citation.Candidate]
							if !ok {
								f = spread.Finding{Revision: end, Key: signal.Key}
							}
							doc.Corrections[id] = SpreadCorrection{Issue: n, Finding: f}
							legacy[n] = append(legacy[n], id)
							break
						}
					}
				}
			}
		}
	}
	for id, k := range doc.Dispositions {
		if k.Issue == 0 || k.Correction != "" {
			continue
		}
		candidates := legacy[k.Issue]
		slices.SortFunc(candidates, func(a, b string) int {
			return doc.Summaries[doc.Corrections[b].Finding.Revision].Sequence - doc.Summaries[doc.Corrections[a].Finding.Revision].Sequence
		})
		for _, candidate := range candidates {
			f := doc.Corrections[candidate].Finding
			if f.Key.Measure != k.Key.Measure || f.Key.Class != k.Key.Class {
				continue
			}
			key, err := spread.TranslateFindingKey(s.historyGit(ctx), paths.Classify, history, f, doc.Cursor)
			if err != nil {
				return err
			}
			if key == k.Key {
				k.Correction = candidate
				doc.Dispositions[id] = k
				break
			}
		}
	}
	return nil
}

func (s *Kindling) observeCorrections(ctx context.Context, doc *spreadDocument, history []string, end string, settings spread.Settings, paths config.Architecture) error {
	active := slices.DeleteFunc(slices.Sorted(maps.Keys(doc.Corrections)), func(id string) bool { return doc.Corrections[id].settled() })
	if len(active) == 0 {
		return nil
	}
	scan := correctionScan{s: s, positions: map[string]int{}, issues: map[int]github.Issue{}, merges: map[int][]github.PR{}}
	for j, rev := range history {
		scan.positions[rev] = j
	}
	ranges := map[int]correctionRange{}
	windows := map[string]spread.Window{}
	window := func(revision string) (spread.Window, error) {
		if w, ok := windows[revision]; ok {
			return w, nil
		}
		prs, err := scan.mergedPRs(ctx)
		if err != nil {
			return spread.Window{}, err
		}
		w, err := s.measureHistoryWithPRs(ctx, revision, settings, paths, prs)
		windows[revision] = w
		return w, err
	}
	for _, id := range active {
		c := doc.Corrections[id]
		r, ok := ranges[c.Issue]
		if !ok {
			var err error
			r, err = scan.rangeFor(ctx, c.Issue)
			if err != nil {
				return err
			}
			ranges[c.Issue] = r
		}
		if r.state == correctionUnmatched && c.First != "" && (!slices.Contains(history, c.First) || !slices.Contains(history, c.Last)) {
			c.State, c.Detail = correctionMissing, "history gap at a recorded correction commit"
			doc.Corrections[id] = c
			continue
		}
		c.State, c.Detail, c.Tasks, c.PullRequests = r.state, r.detail, r.tasks, r.prs
		c.First, c.Last, c.Have, c.Want = "", "", 0, 0
		if c.State == "" {
			c.First, c.Last = history[r.first], history[r.last]
			c.Have, c.Want = min(settings.Window, max(0, r.last-scan.positions[end])), settings.Window
			switch {
			case r.first+1+settings.Window >= len(history):
				c.State, c.Detail = correctionMissing, "insufficient first-parent history before correction"
			case c.Have < c.Want:
				c.State = correctionFilling
			default:
				b, err := window(history[r.first+1])
				if err != nil {
					return err
				}
				a, err := window(history[r.last-settings.Window])
				if err != nil {
					return err
				}
				f := c.Finding
				if strings.HasPrefix(id, "window:") && (f.Key.Unit && len(f.UnitFiles) == 0 || f.Key.Measure == spread.SeparateGroups && len(f.Groups[0]) == 0) {
					// Recover full inventories from an older summary at its own
					// pinned configuration, even below today's selection floors.
					origin := doc.Summaries[f.Revision]
					if at, ok := scan.positions[f.Revision]; ok && origin.Settings.Window > 0 && at+origin.Settings.Window < len(history) {
						changes, err := spread.ReadWindow(s.historyGit(ctx), f.Revision, origin.Settings.Window, origin.Paths.Classify)
						if err != nil {
							return err
						}
						w, err := spread.MeasureWindow(changes, origin.Settings)
						if err != nil {
							return err
						}
						f = w.Finding(w.Observation(f.Key))
						c.Finding = f
					}
				}
				result, err := spread.CompareCorrection(s.historyGit(ctx), paths.Classify, history, b, a, f)
				if err != nil {
					return err
				}
				c.State, c.Result = correctionCompared, &result
			}
		}
		doc.Corrections[id] = c
	}
	return nil
}

// settleCorrections runs after selection. The evaluation that first records
// a comparison still sees its key as covered. The next evaluation is fresh.
func (d *spreadDocument) settleCorrections(compared bool) {
	for id, k := range d.Dispositions {
		if k.Issue == 0 || !k.Key.Active() {
			continue
		}
		c, ok := d.Corrections[k.Correction]
		if !ok || !c.settled() {
			continue
		}
		if !compared && c.State == correctionCompared {
			continue
		}
		if c.State == correctionCompared {
			k.Disposition = spread.Disposition{}
		} else {
			k.Judge(k.Judged, d.Settings, c.Detail)
		}
		k.Correction = ""
		d.Dispositions[id] = k
	}
}
