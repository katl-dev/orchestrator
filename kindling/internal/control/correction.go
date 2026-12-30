package control

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

const (
	correctionOpen            = "open"
	correctionAwaitingHistory = "waiting for default-branch history"
	correctionFilling         = "filling"
	correctionMissing         = "missing evidence"
	correctionUnmatched       = "closed without correction"
	correctionCompared        = "compared"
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
	UnseenMerges        []string `json:",omitempty"`
	DesignPR            int      `json:",omitempty"`
	OpenTasks           []int    `json:",omitempty"`
	UnfiledTasks        int      `json:",omitempty"`
}

func (c SpreadCorrection) settled() bool {
	return c.State == correctionCompared || c.State == correctionMissing || c.State == correctionUnmatched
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
		var merges map[int]issue.SpreadMerge
		var filed map[int]map[string]int
		if err := json.Unmarshal([]byte(mergesJSON), &merges); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(filedJSON), &filed); err != nil {
			return nil, err
		}
		for pr, merge := range merges {
			for key, cohort := range merge.Cohorts {
				number := filed[pr][key]
				if number == 0 {
					continue
				}
				for _, identity := range cohort {
					id := fmt.Sprintf("head:%d:%s:%s", pr, key, identity.ID)
					head[id] = SpreadCorrection{Issue: number, SourcePR: pr, Finding: spread.Finding{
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
	unseenMerges  []string
	designPR      int
	openTasks     []int
	unfiledTasks  int
}

func (r *correctionRange) closedIncomplete(detail string) {
	r.state, r.detail = correctionUnmatched, detail
	if len(r.unseenMerges) > 0 {
		slices.Sort(r.unseenMerges)
		r.unseenMerges = slices.Compact(r.unseenMerges)
		r.state, r.detail = correctionAwaitingHistory, ""
	}
}

func (r *correctionRange) setImplementationSpan(implementation map[int]int) {
	r.prs = slices.Collect(maps.Keys(implementation))
	slices.SortFunc(r.prs, func(a, b int) int {
		return cmp.Or(cmp.Compare(implementation[b], implementation[a]), cmp.Compare(a, b))
	})
	if len(r.prs) > 0 {
		r.first, r.last = implementation[r.prs[0]], implementation[r.prs[len(r.prs)-1]]
	}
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
		if number, ok := prIssue(pr, scan.s.gh.Repo); ok && number == n {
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

type correctionMerge struct {
	at int
	pr github.PR
}

func (scan *correctionScan) defaultMerges(prs []github.PR) (merges []correctionMerge, unseen []string) {
	seen := map[int]bool{}
	for _, pr := range prs {
		if seen[pr.Number] || pr.Base.Ref != scan.s.defaultBranch || pr.MergeCommitSHA == "" {
			continue
		}
		seen[pr.Number] = true
		if i, ok := scan.positions[pr.MergeCommitSHA]; ok {
			merges = append(merges, correctionMerge{at: i, pr: pr})
		} else {
			unseen = append(unseen, pr.MergeCommitSHA)
		}
	}
	slices.SortFunc(merges, func(a, b correctionMerge) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.pr.Number, b.pr.Number))
	})
	return merges, unseen
}

func (scan *correctionScan) rangeFor(ctx context.Context, n int, revision string) (correctionRange, error) {
	result := correctionRange{first: -1, last: -1}
	i, err := scan.issue(ctx, n)
	if err != nil {
		return result, err
	}
	if i.Number == 0 {
		result.state, result.detail = correctionMissing, "standing issue unavailable"
		return result, nil
	}
	doc, err := scan.s.store.load(n)
	if err != nil {
		return result, err
	}
	design := doc.Ledger.LastDesigned() != nil || i.HasLabel(scan.s.config().Issues.DesignLabel)
	if i.State != "closed" {
		result.state = correctionOpen
		if !design {
			return result, nil
		}
	}
	prs, err := scan.mergedWork(ctx, n)
	if err != nil {
		return result, err
	}
	merges, unseen := scan.defaultMerges(prs)
	implementation := map[int]int{}
	findingAt, bounded := scan.positions[revision]
	recordImplementation := func(merges []correctionMerge, unseen []string) bool {
		result.unseenMerges = append(result.unseenMerges, unseen...)
		found := false
		for _, m := range merges {
			// First-parent positions count back from the newest commit.
			if bounded && m.at >= findingAt {
				continue
			}
			implementation[m.pr.Number] = m.at
			found = true
		}
		return found
	}
	if !design {
		found := recordImplementation(merges, unseen)
		result.setImplementationSpan(implementation)
		if !found || len(result.unseenMerges) > 0 {
			result.closedIncomplete("no matching merge on the default branch")
		}
		return result, nil
	}

	// Use the same authored draft set as filing, and resolve each origin key
	// via the design's filing record so matched tasks count as implementation.
	drafts := doc.DraftsInForce()
	documentation := map[int]bool{}
	for _, m := range merges {
		pr := m.pr
		merged, _, _ := doc.MergedAuthorDrafts(pr.Head.SHA, config.RoleDesigner)
		branch, managed := prIssue(pr, scan.s.gh.Repo)
		if merged == nil && (!managed || branch != n) {
			continue
		}
		documentation[pr.Number] = true
		if result.designPR != 0 {
			continue
		}
		result.designPR = pr.Number
		if merged != nil {
			drafts = merged
		}
	}
	missing := drafts == nil
	if drafts != nil {
		for _, d := range drafts.Drafts {
			if d.Kind != draftTask {
				continue
			}
			if task := doc.Filed[n][d.FilingKey()]; task != 0 {
				result.tasks = append(result.tasks, task)
			} else {
				missing = true
				result.unfiledTasks++
			}
		}
	}
	slices.Sort(result.tasks)
	result.tasks = slices.Compact(result.tasks)
	for _, task := range result.tasks {
		ghIssue, err := scan.issue(ctx, task)
		if err != nil {
			return result, err
		}
		if ghIssue.Number == 0 {
			missing = true
			continue
		}
		if ghIssue.State != "closed" {
			result.state, result.detail = correctionOpen, "implementation tasks still open"
			result.openTasks = append(result.openTasks, task)
		}
		prs, err := scan.mergedWork(ctx, task)
		if err != nil {
			return result, err
		}
		merges, unseen := scan.defaultMerges(prs)
		merges = slices.DeleteFunc(merges, func(m correctionMerge) bool { return documentation[m.pr.Number] })
		if !recordImplementation(merges, unseen) {
			missing = true
		}
	}
	result.setImplementationSpan(implementation)
	if result.state == "" && (missing || len(result.tasks) == 0 || len(result.unseenMerges) > 0) {
		detail := "missing implementation"
		if result.first >= 0 {
			detail = "partial implementation"
		}
		result.closedIncomplete(detail)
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
	type rangeKey struct {
		issue    int
		revision string
	}
	ranges := map[rangeKey]correctionRange{}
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
		key := rangeKey{issue: c.Issue, revision: c.Finding.Revision}
		r, ok := ranges[key]
		if !ok {
			var err error
			r, err = scan.rangeFor(ctx, key.issue, key.revision)
			if err != nil {
				return err
			}
			ranges[key] = r
		}
		if (r.state == correctionUnmatched || r.state == correctionAwaitingHistory) &&
			c.First != "" && (!slices.Contains(history, c.First) || !slices.Contains(history, c.Last)) {
			c.State, c.Detail = correctionMissing, "history gap at a recorded correction commit"
			c.Have, c.Want = 0, 0
			doc.Corrections[id] = c
			continue
		}
		if r.state == correctionAwaitingHistory {
			// GitHub is read after the fetch. Retry with a fetch made after
			// observing these merges before declaring their history missing.
			if slices.Equal(c.UnseenMerges, r.unseenMerges) {
				r.state, r.detail = correctionMissing, "default-branch merge missing from first-parent history"
			}
			c.UnseenMerges = r.unseenMerges
		} else {
			c.UnseenMerges = nil
		}
		c.State, c.Detail, c.Tasks, c.PullRequests = r.state, r.detail, r.tasks, r.prs
		c.DesignPR, c.OpenTasks, c.UnfiledTasks = r.designPR, r.openTasks, r.unfiledTasks
		c.First, c.Last, c.Have, c.Want = "", "", 0, 0
		if c.State == "" {
			c.First, c.Last = history[r.first], history[r.last]
			switch have := min(settings.Window, max(0, r.last-scan.positions[end])); {
			case r.first+1+settings.Window >= len(history):
				c.State, c.Detail = correctionMissing, "insufficient first-parent history before correction"
			case have < settings.Window:
				c.State = correctionFilling
				c.Have, c.Want = have, settings.Window
			default:
				c.Have, c.Want = have, settings.Window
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

// A comparison or a terminal evidence gap releases the key for the next
// evaluation. An unmatched close can apply its revisit level immediately.
func (d *spreadDocument) settleCorrections(afterSelection bool) {
	for id, k := range d.Dispositions {
		if k.Issue == 0 || !k.Key.Active() {
			continue
		}
		c, ok := d.Corrections[k.Correction]
		if !ok || !c.settled() {
			continue
		}
		if !afterSelection && c.State != correctionUnmatched {
			continue
		}
		if c.State == correctionUnmatched {
			k.Judge(k.Judged, d.Settings, c.Detail)
		} else {
			k.Disposition = spread.Disposition{}
		}
		k.Correction = ""
		d.Dispositions[id] = k
	}
}
