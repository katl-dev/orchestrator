package workitem

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/architecturereview"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

type spreadMerge struct {
	Read          spreadread.Request
	Started       time.Time
	Active        map[string]architectureCitation
	DecisionPaths map[string][]string // Checked squash paths for a surviving author candidate.
	Checked       bool
	Failure       string
	Filed         map[int]map[string]spreadFilingOutcome // Per original judgment round and candidate.
}

type spreadFilingOutcome struct {
	filing.SpreadOutcome
	DuplicateKey string
}

type spreadDuplicate struct {
	text  issues.Text
	draft int // One-based index in the combined filing batch.
	issue int // Existing issue accepted by the checker and open at filing.
}

func (r reviewController) fileHeadArchitecture(ctx context.Context, key controlplane.Key, issue int, pr github.PR, drafts []filing.Draft, filed filing.Result, duplicates []spreadDuplicate) (bool, time.Duration, error) {
	var record headArchitecture
	var row gateCheckRow
	if err := row.load(ctx, r.store, architectureKey(key, pr.Number), &record); err != nil {
		return false, 0, err
	}
	prior := record.latestMeasured()
	if prior == nil || !record.hasCorrections(prior.Active) {
		return true, 0, nil
	}
	if record.Merge == nil {
		read := prior.Read
		read.Base, read.End, read.Prior = "", "", prior.Head.Revision
		read.Merged, read.Page = true, 0
		if len(prior.Head.Decisions) != 0 {
			read.Account = &spread.DecisionAccount{Revision: prior.Head.Revision, Groups: prior.Head.Decisions}
		}
		record.Merge = &spreadMerge{Read: read, Started: r.now()}
		if err := row.write(ctx, r.store, "review", &record); err != nil {
			return false, 0, err
		}
	}
	merge := record.Merge
	if !merge.Checked || merge.Failure != "" {
		head, problem, err := r.readMergedSpread(ctx, pr, merge)
		if err != nil {
			return false, 0, err
		}
		merge.Checked, merge.Failure = head != nil, problem
		if head != nil {
			merge.keepEvidence(prior, head)
		}
		if err := row.write(ctx, r.store, "review", &record); err != nil {
			return false, 0, err
		}
	}
	if merge.Failure != "" {
		_, err := r.store.RecordEventOnce(ctx, key, fmt.Sprintf("spread-merge-unjudged:%d", pr.Number),
			fmt.Sprintf("Spread corrections for #%d are awaiting measurement. %s", pr.Number, merge.Failure))
		return false, 0, err
	}
	if !merge.Checked {
		return false, 0, nil
	}
	if !record.hasCorrections(merge.Active) {
		return true, 0, nil
	}

	filer, ok := r.filer.(architecturereview.SpreadFiler)
	if !ok {
		return false, 0, errors.New("spread follow-up filing is unavailable")
	}
	home, err := r.issues.Issue(ctx, issue)
	if err != nil {
		return false, 0, err
	}
	corpus, standing := spreadDuplicateCorpus(drafts, filed, duplicates)
	survivors := make(map[architectureCitation][]string)
	for id, citation := range merge.Active {
		survivors[citation] = merge.DecisionPaths[id]
	}
	if merge.Filed == nil {
		merge.Filed = make(map[int]map[string]spreadFilingOutcome)
	}
	for i, round := range record.Rounds {
		if _, done := merge.Filed[i+1]; done {
			continue
		}
		outcomes := make(map[string]spreadFilingOutcome)
		var answers []roles.SpreadAnswer
		round.Context = round.Context.Clone()
		for _, answer := range round.Judgment.Answers {
			if answer.Decision != "issue" {
				continue
			}
			answer.Candidates = slices.DeleteFunc(slices.Clone(answer.Candidates), func(c roles.SpreadCitation) bool {
				_, survives := survivors[architectureCitation{Round: i + 1, Candidate: c.Candidate}]
				return !survives
			})
			if len(answer.Candidates) == 0 {
				continue
			}
			for j := range answer.Candidates {
				citation := &answer.Candidates[j]
				if paths := survivors[architectureCitation{Round: i + 1, Candidate: citation.Candidate}]; len(paths) != 0 {
					refreshDecisionCitation(round.Context, citation, paths)
				}
			}
			duplicate, err := duplicateSpreadCorrection(round, answer, corpus)
			if err != nil {
				return false, 0, err
			}
			if duplicate != 0 {
				for _, c := range answer.Candidates {
					outcomes[c.Candidate] = standing[duplicate]
				}
				continue
			}
			answers = append(answers, answer)
		}
		if len(answers) != 0 {
			// The original judgment and surviving candidate IDs recover any
			// filing already created before this round's outcomes were saved.
			bindings, after, err := architecturereview.FileHead(ctx, filer, pr, home, filing.SpreadReview{
				ID:              round.Reviewer,
				Evidence:        round.Context,
				RequiredSection: round.Section,
				Answers:         answers,
			})
			if err != nil || after != 0 {
				return false, after, err
			}
			for _, answer := range answers {
				for _, c := range answer.Candidates {
					binding, ok := bindings[c.Candidate]
					if !ok || binding.State == filing.SpreadPending {
						return false, 0, nil
					}
					outcomes[c.Candidate] = spreadFilingOutcome{SpreadOutcome: binding}
				}
			}
		}
		if len(outcomes) != 0 {
			merge.Filed[i+1] = outcomes
			if err := row.write(ctx, r.store, "review", &record); err != nil {
				return false, 0, err
			}
		}
	}
	var linked, unfiled int
	for _, outcomes := range merge.Filed {
		for _, outcome := range outcomes {
			if outcome.Issue != 0 {
				linked++
			} else {
				unfiled++
			}
		}
	}
	_, err = r.store.RecordEventOnce(ctx, key, fmt.Sprintf("spread-followups:%d", pr.Number),
		fmt.Sprintf("Spread corrections for #%d settled with %d candidate links to standing issues and %d candidates unfiled.", pr.Number, linked, unfiled))
	return err == nil, 0, err
}

func (merge *spreadMerge) keepEvidence(prior *architectureRound, head *spreadread.HeadResult) {
	merge.Active = carryArchitecture(prior, head)
	// Rechecking the same author account can keep a qualifying group after
	// it loses sites. The original citation continues to identify the filing.
	decisions := spread.MatchDecisions(*prior.Head, head.Head)
	for _, old := range slices.Sorted(maps.Keys(decisions)) {
		id := decisions[old]
		if citation, ok := prior.Active[old]; ok && merge.Active[id].Round == 0 {
			merge.Active[id] = citation
		}
	}
	merge.DecisionPaths = make(map[string][]string)
	for _, identity := range head.Head.Identities {
		if identity.Kind != spread.AuthorDecision || merge.Active[identity.ID].Round == 0 {
			continue
		}
		paths := make(map[string]bool)
		for _, site := range identity.CheckedSites {
			paths[site.Path] = true
		}
		merge.DecisionPaths[identity.ID] = slices.Sorted(maps.Keys(paths))
	}
}

func refreshDecisionCitation(context *roles.ArchitectureContext, citation *roles.SpreadCitation, paths []string) {
	for i := range context.Candidates {
		candidate := &context.Candidates[i]
		if candidate.ID != citation.Candidate {
			continue
		}
		var selected []string
		for _, id := range citation.Evidence {
			if path := candidate.Sites[id]; slices.Contains(paths, path) && !slices.Contains(selected, path) {
				selected = append(selected, path)
			}
		}
		for _, path := range paths {
			if len(selected) >= len(citation.Evidence) {
				break
			}
			if !slices.Contains(selected, path) {
				selected = append(selected, path)
			}
		}
		candidate.Sites = make(map[string]string, len(selected))
		citation.Evidence = nil
		for j, path := range selected {
			id := strconv.Itoa(j + 1)
			candidate.Sites[id] = path
			citation.Evidence = append(citation.Evidence, id)
		}
		return
	}
}

func (r reviewController) readMergedSpread(ctx context.Context, pr github.PR, merge *spreadMerge) (*spreadread.HeadResult, string, error) {
	if merge.Read.End == "" {
		if !gitdiff.IsObjectID(pr.MergeOID) {
			fresh, err := r.issues.RefreshPR(ctx, pr.Number)
			if err != nil {
				return nil, "", err
			}
			pr.MergeOID = fresh.MergeOID
		}
		if !gitdiff.IsObjectID(pr.MergeOID) {
			if !r.now().Before(merge.Started.Add(spreadReadWait)) {
				return nil, "The merged commit could not be observed.", nil
			}
			return nil, "", nil
		}
		merge.Read.End = pr.MergeOID
		merge.Started = r.now()
	}
	return r.readSpreadHead(ctx, &merge.Read, &merge.Started)
}

func spreadDuplicateCorpus(drafts []filing.Draft, filed filing.Result, duplicates []spreadDuplicate) (map[int]issues.Text, map[int]spreadFilingOutcome) {
	// A citation can name an existing issue directly. A draft only covers a
	// correction after filing has assigned it a standing issue.
	corpus := make(map[int]issues.Text)
	standing := make(map[int]spreadFilingOutcome)
	for i, duplicate := range duplicates {
		number := duplicate.issue
		var key string
		if draft := duplicate.draft; draft > 0 && draft <= len(filed.Issues) {
			number, key = filed.Issues[draft-1], drafts[draft-1].Key
		}
		if number != 0 {
			corpus[i+1] = duplicate.text
			standing[i+1] = spreadFilingOutcome{
				SpreadOutcome: filing.SpreadOutcome{State: filing.SpreadCovered, Issue: number},
				DuplicateKey:  key,
			}
		}
	}
	return corpus, standing
}

func (record headArchitecture) hasCorrections(active map[string]architectureCitation) bool {
	for _, citation := range active {
		for _, answer := range record.Rounds[citation.Round-1].Judgment.Answers {
			if answer.Decision == "issue" && slices.ContainsFunc(answer.Candidates, func(c roles.SpreadCitation) bool {
				return c.Candidate == citation.Candidate
			}) {
				return true
			}
		}
	}
	return false
}

func duplicateSpreadCorrection(round architectureRound, answer roles.SpreadAnswer, duplicates map[int]issues.Text) (int, error) {
	if answer.Correction == nil || len(duplicates) == 0 {
		return 0, nil
	}
	title, body, err := round.Context.RenderCorrection(answer, round.Section)
	if err != nil {
		return 0, err
	}
	match, _ := issues.Duplicate(issues.Text{Title: title.Markdown(), Body: body.Markdown()}, duplicates, nil)
	return match.Number, nil
}
