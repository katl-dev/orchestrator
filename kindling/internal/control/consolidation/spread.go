package consolidation

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spreadissue"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func (s *Heads) spreadBase(o issue.Snapshot) string {
	if o.PR.Merged {
		return o.PR.MergeCommitSHA + "^"
	}
	if o.PR.Base.Ref != "" {
		return "origin/" + o.PR.Base.Ref
	}
	return s.base()
}

func (s *Heads) measureSpread(ctx context.Context, o issue.Snapshot, selected map[string]bool, accounts ...spread.DecisionAccount) (spread.Head, error) {
	head := o.PR.Head.SHA
	if o.PR.Merged {
		head = o.PR.MergeCommitSHA
		if head == "" {
			return spread.Head{}, fmt.Errorf("merged PR #%d has no merge commit SHA", o.PR.Number)
		}
	}
	cfg := s.config()
	if len(cfg.Architecture.Code) == 0 && len(cfg.Architecture.Tests) == 0 {
		return spread.Head{}, nil
	}
	base := s.spreadBase(o)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	git := s.git.LiteralMirrorGit(ctx)
	if selected != nil {
		return spread.SurvivingHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, selected, accounts...)
	}
	return spread.MeasureHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, accounts...)
}

func spreadPaths(a roles.SpreadAnswer, candidates []spread.Candidate) []string {
	var paths []string
	for _, citation := range a.Candidates {
		for _, c := range candidates {
			if c.ID == citation.Candidate {
				paths = append(paths, c.Paths...)
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// SpreadDraft is what an answer about repeated edits would file, or why it
// cannot be filed.
func SpreadDraft(a roles.SpreadAnswer, candidates []spread.Candidate, pr int) (issue.Draft, error) {
	var evidence strings.Builder
	heading := "Repeated-edit evidence"
	for _, citation := range a.Candidates {
		for _, c := range candidates {
			if c.ID != citation.Candidate {
				continue
			}
			if c.Kind == spread.AuthorDecision {
				heading = "Spread evidence"
			}
			fmt.Fprintf(&evidence, "\n- %s across %d files\n", issue.SpreadDescription(c, 256), c.FileCount)
			for _, id := range citation.Evidence {
				index, err := strconv.Atoi(id)
				if err == nil && index >= 1 && index <= len(c.Sites) {
					site := c.Sites[index-1]
					fmt.Fprintf(&evidence, "  - %s:%d: %s to %s\n", issue.QuoteSpread(site.Path), site.NewLine,
						issue.QuoteSpread(issue.TruncateBytes(site.Before, 256)), issue.QuoteSpread(issue.TruncateBytes(site.After, 256)))
				}
			}
		}
	}
	return spreadissue.Draft(a, issue.SpreadKey(a, pr), heading+":"+evidence.String(), spreadPaths(a, candidates)...)
}

type binding struct {
	Key          string
	DuplicateKey string
	Issue        int
	Paths        []string
	Cohort       []spread.HeadIdentity
}

func (s *Heads) spreadDraftsForHead(ctx context.Context, o *issue.Snapshot, found *Filing, duplicates []issue.Draft) ([]issue.Draft, error) {
	cfg := s.config().Architecture
	if len(cfg.Code)+len(cfg.Tests) == 0 {
		return nil, nil
	}
	byHead := map[string][]spreadJudgment{}
	var first string
	author, _ := o.Ledger.Authorship(o.PR.Head.SHA, config.RoleImplementer, false)
	recordAccount := o.PR.Merged && author != nil && author.DecisionAccount != nil && len(author.DecisionAccount.Groups) > 0
	accounts := recordAccount
	for i, a := range o.Ledger.Attempts {
		if a.PR != o.PR.Number || !a.ArchJudgment() {
			continue
		}
		kinds := map[string]spread.CandidateKind{}
		for _, c := range a.SpreadCandidates {
			kinds[c.ID] = c.Kind
		}
		for _, answer := range a.SpreadAnswers {
			if answer.Decision == "issue" {
				for _, c := range answer.Candidates {
					if kind, known := kinds[c.Candidate]; known {
						accounts = accounts || kind == spread.AuthorDecision
						byHead[a.Head] = append(byHead[a.Head], spreadJudgment{i, c.Candidate})
						if first == "" {
							first = a.Head
						}
					}
				}
			}
		}
	}
	if first == "" && !recordAccount {
		return nil, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if o.PR.Merged {
		if o.PR.MergeCommitSHA == "" {
			detail, err := s.tracker.PR(readCtx, o.PR.Number)
			if err != nil {
				return nil, err
			}
			if !detail.Merged || detail.MergeCommitSHA == "" {
				return nil, fmt.Errorf("merged PR #%d has no merge commit SHA", o.PR.Number)
			}
			pr := *o.PR
			pr.MergeCommitSHA = detail.MergeCommitSHA
			o.PR = &pr
		}
		// Fetch the squash before measuring source heads against its parent.
		if !s.git.HasCommit(readCtx, o.PR.MergeCommitSHA) {
			if err := s.git.Sync(readCtx); err != nil {
				return nil, err
			}
			if !s.git.HasCommit(readCtx, o.PR.MergeCommitSHA) {
				return nil, fmt.Errorf("merge commit %s for PR #%d is missing after fetch", o.PR.MergeCommitSHA, o.PR.Number)
			}
		}
	}
	measurement := spreadMeasurement{s: s, o: *o, accounts: accounts, heads: map[string]spread.Head{}}
	if accounts && first != "" {
		measurement.translations = map[string]spread.Translation{}
	}
	var carried map[spreadJudgment]string
	if first != "" {
		var err error
		carried, err = measurement.carry(readCtx, byHead, first)
		if err != nil {
			return nil, err
		}
	}
	selected := map[string]bool{}
	for judgment, id := range carried {
		if judgment.attempt >= 0 {
			selected[id] = true
		}
	}
	var prHead spread.Head
	var account []spread.DecisionAccount
	if accounts {
		var err error
		prHead, err = measurement.measure(readCtx, o.PR.Head.SHA)
		if err != nil {
			return nil, err
		}
		account = append(account, spread.DecisionAccount{Revision: prHead.Revision, Groups: prHead.Decisions})
	}
	head, err := s.measureSpread(readCtx, *o, selected, account...)
	if err != nil {
		return nil, err
	}
	if o.PR.Merged {
		found.Merged = &issue.SpreadMerge{Revision: head.Revision}
		for _, group := range head.Decisions {
			if len(group.Sites) > 0 {
				found.Merged.Decisions = append(found.Merged.Decisions, group)
			}
		}
		if len(head.Discarded) > 0 {
			s.log.Info("discarded author decision sites at merge", "pr", o.PR.Number, "sites", head.Discarded)
		}
	}
	evidence := spreadFilingEvidence{
		atHead:    spreadIdentitiesByID(prHead),
		surviving: spreadIdentitiesByID(head),
		sites:     map[string][]spread.Site{},
		decisions: spread.MatchDecisions(prHead, head),
		rewrites:  measurement.translations,
		carried:   carried,
		from:      prHead.Revision,
		to:        head.Revision,
	}
	for _, c := range head.Candidates {
		if c.Kind == spread.AuthorDecision {
			evidence.sites[c.ID] = c.Sites
		}
	}
	if len(evidence.decisions) > 0 && evidence.from != evidence.to {
		evidence.squash, err = spread.ReadTreeTranslation(s.git.LiteralMirrorGit(readCtx), evidence.from, evidence.to, cfg.Classify)
		if err != nil {
			return nil, err
		}
	}
	corpus := map[int]issues.Text{}
	for i, duplicate := range duplicates {
		corpus[i+1] = issues.Text{Title: duplicate.Title, Body: duplicate.Body}
	}
	var drafts []issue.Draft
	for i, a := range o.Ledger.Attempts {
		if a.PR != o.PR.Number || !a.ArchJudgment() {
			continue
		}
		for _, answer := range a.SpreadAnswers {
			if answer.Decision != "issue" {
				continue
			}
			key := issue.SpreadKey(answer, o.PR.Number)
			citations, candidates, cohort := evidence.correction(a, i, answer.Candidates)
			if len(citations) == 0 {
				continue
			}
			answer.Candidates = citations
			bound := binding{Key: key, Paths: spreadPaths(answer, candidates), Cohort: cohort}
			if answer.CoveredBy != nil {
				// Recheck coverage at merge. Closed coverage awaits fresh evidence.
				ghIssue, problem, err := s.filing.OpenIssue(ctx, *answer.CoveredBy)
				if err != nil {
					return nil, err
				}
				if problem == "" && s.trusts(ghIssue.User.Login) && !issue.IsEpic(ghIssue) {
					bound.Issue = *answer.CoveredBy
					found.bindings = append(found.bindings, bound)
				} else if o.PR.Merged {
					found.Unfiled = append(found.Unfiled, fmt.Sprintf("%s: coverage #%d is no longer admitted open work", key, *answer.CoveredBy))
				}
				continue
			}
			d, err := SpreadDraft(answer, candidates, o.PR.Number)
			if err != nil {
				if o.PR.Merged {
					found.Unfiled = append(found.Unfiled, key+": "+err.Error())
				}
				continue
			}
			// Keep the duplicate finding when its draft covers the same correction.
			d.Key = key
			if match, matched := issues.Duplicate(issues.Text{Title: d.Title, Body: d.Body}, corpus, func(int) bool { return true }); matched {
				bound.DuplicateKey = duplicates[match.Number-1].Key
			} else {
				drafts = append(drafts, d)
			}
			found.bindings = append(found.bindings, bound)
		}
	}
	return drafts, nil
}

type spreadFilingEvidence struct {
	atHead, surviving map[string]spread.HeadIdentity
	sites             map[string][]spread.Site
	decisions         map[string]string
	rewrites          map[string]spread.Translation
	carried           map[spreadJudgment]string
	squash            spread.Translation
	from, to          string
}

func spreadIdentitiesByID(head spread.Head) map[string]spread.HeadIdentity {
	identities := make(map[string]spread.HeadIdentity, len(head.Identities))
	for _, identity := range head.Identities {
		identities[identity.ID] = identity
	}
	return identities
}

func (e spreadFilingEvidence) correction(a ledger.Attempt, attempt int, cited []roles.SpreadCitation) ([]roles.SpreadCitation, []spread.Candidate, []spread.HeadIdentity) {
	var citations []roles.SpreadCitation
	var candidates []spread.Candidate
	var cohort []spread.HeadIdentity
	for _, citation := range cited {
		id := e.carried[spreadJudgment{attempt, citation.Candidate}]
		index := slices.IndexFunc(a.SpreadCandidates, func(c spread.Candidate) bool { return c.ID == citation.Candidate })
		if id == "" || index < 0 {
			continue
		}
		candidate := a.SpreadCandidates[index]
		survivingID := id
		if candidate.Kind == spread.AuthorDecision {
			survivingID = e.decisions[id]
		}
		identity, ok := e.surviving[survivingID]
		if !ok {
			continue
		}
		if candidate.Kind == spread.AuthorDecision {
			// Membership describes the complete judged cohort, including names
			// retired at the squash. CheckedSites describes only surviving additions.
			identity.ID, identity.Decision = candidate.ID, candidate.Decision
			identity.Key = e.atHead[id].Key
			if e.from != e.to {
				identity.Key, _ = e.squash.TranslateKey(identity.Key, e.from)
			}
			candidate.Paths = nil
			for _, name := range identity.Key.Names(e.to) {
				candidate.Paths = append(candidate.Paths, name.Path)
			}
			candidate.Sites = e.decisionSites(a.Head, candidate.Sites, citation.Evidence, e.sites[survivingID])
			citation.Evidence = nil
			for i := range candidate.Sites {
				citation.Evidence = append(citation.Evidence, strconv.Itoa(i+1))
			}
		}
		citations = append(citations, citation)
		candidates = append(candidates, candidate)
		cohort = append(cohort, identity)
	}
	return citations, candidates, cohort
}

func (e spreadFilingEvidence) currentPath(revision, path string) string {
	name := spread.Name{Revision: revision, Path: path}
	for range len(e.rewrites) {
		step, ok := e.rewrites[name.Revision]
		if !ok || name.Revision == e.from || name.State != spread.Live {
			break
		}
		name = step.Follow(name).Name
	}
	if e.from != e.to && name.State == spread.Live {
		name.Revision = e.from
		name = e.squash.Follow(name).Name
	}
	if name.State != spread.Live {
		return ""
	}
	return name.Path
}

// Keep the cited paths where they still support the correction, then replace
// lost citations in path order.
func (e spreadFilingEvidence) decisionSites(revision string, judged []spread.Site, cited []string, checked []spread.Site) []spread.Site {
	byPath := map[string]spread.Site{}
	for _, site := range checked {
		byPath[site.Path] = site
	}
	var sites []spread.Site
	add := func(path string) {
		if site, ok := byPath[path]; ok && len(sites) < len(cited) {
			sites = append(sites, site)
			delete(byPath, path)
		}
	}
	for _, id := range cited {
		i, err := strconv.Atoi(id)
		if err == nil && i >= 1 && i <= len(judged) {
			add(e.currentPath(revision, judged[i-1].Path))
		}
	}
	for _, site := range checked {
		add(site.Path)
	}
	return sites
}
