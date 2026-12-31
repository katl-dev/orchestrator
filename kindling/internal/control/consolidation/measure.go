package consolidation

import (
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/spread"
)

// spreadMeasurement keeps one measurement per revision during a judgment
// walk. Author accounts are needed for review and when retaining or rechecking
// author decisions at merge.
type spreadMeasurement struct {
	s            *Heads
	o            issue.Snapshot
	accounts     bool
	synced       bool
	heads        map[string]spread.Head
	translations map[string]spread.Translation // optional path continuity for citations
}

func (m *spreadMeasurement) measure(ctx context.Context, revision string) (spread.Head, error) {
	if h, seen := m.heads[revision]; seen {
		return h, nil
	}
	found, err := m.s.revision(ctx, m.o, revision, &m.synced)
	if err != nil {
		return spread.Head{}, err
	}
	if !found {
		m.heads[revision] = spread.Head{}
		return spread.Head{}, nil
	}

	var account spread.DecisionAccount
	var revisions []string
	if m.accounts {
		author, rewrites := m.o.Ledger.Authorship(revision, config.RoleImplementer, false)
		if author != nil {
			if author.DecisionAccount != nil {
				account = *author.DecisionAccount
			} else {
				// Legacy coordinates cannot authenticate the cited text.
				for _, group := range author.Decisions {
					account.Discarded = append(account.Discarded, group.Sites...)
				}
			}
			account.Revision = author.Head
			if len(account.Groups) > 0 {
				for _, rewrite := range rewrites {
					revisions = append(revisions, rewrite.From)
				}
			}
		}
	}

	cfg := m.s.config()
	git, base := m.s.git.LiteralMirrorGit(ctx), m.o.DiffBase(m.s.base())
	var h spread.Head
	for _, rev := range append(revisions, revision) {
		if cached, seen := m.heads[rev]; seen {
			h = cached
		} else {
			if rev == revision || m.s.git.HasCommit(ctx, rev) {
				h, err = spread.MeasureHead(git, base, rev, cfg.Architecture.Classify, cfg.Spread, account)
				if err != nil {
					return spread.Head{}, err
				}
			} else {
				h = spread.Head{}
			}
			m.heads[rev] = h
		}
		if h.Revision == "" {
			// Missing text breaks continuity just like a discarded site.
			for _, group := range account.Groups {
				for _, site := range group.Sites {
					account.Discarded = append(account.Discarded, site.DecisionSite)
				}
			}
			account.Groups = nil
		} else {
			account = spread.DecisionAccount{Revision: rev, Groups: h.Decisions, Discarded: h.Discarded}
		}
	}
	return h, nil
}

// spreadRevisions walks the deliveries back in ledger order. A rewrite
// names its source head. An unrecorded head or a delivery without From
// follows the previous delivery or restore. A restore abandons the nit
// delivery, and its Head is the predecessor of what follows, even when
// no delivery recorded that head.
func spreadRevisions(attempts []ledger.Attempt, from, head string) []string {
	var rows []*ledger.Attempt
	for i := range attempts {
		a := &attempts[i]
		switch {
		case a.Outcome == ledger.OutcomeRestored:
			for j, previous := range slices.Backward(rows) {
				if previous.Outcome != ledger.OutcomeRestored && previous.Head == a.From {
					rows = rows[:j]
					break
				}
			}
			rows = append(rows, a)
		case spreadDelivery(*a):
			rows = append(rows, a)
		}
	}

	deliveries := map[string]int{}
	for _, a := range rows {
		if a.Outcome != ledger.OutcomeRestored {
			deliveries[a.Head]++
		}
	}
	revisions := []string{head}
	seekDelivery := deliveries[head] == 0
	for _, a := range slices.Backward(rows) {
		if head == from {
			break
		}
		if a.Outcome == ledger.OutcomeRestored {
			if seekDelivery {
				if a.Head != head {
					head = a.Head
					revisions = append(revisions, head)
				}
				seekDelivery = deliveries[head] == 0
			}
			continue
		}
		deliveries[a.Head]--
		if seekDelivery && a.Head != head {
			head = a.Head
			revisions = append(revisions, head)
		}
		if a.Head != head || head == from {
			continue
		}
		seekDelivery = !a.Rewrote() || a.From == a.Head
		if !seekDelivery {
			head = a.From
			revisions = append(revisions, head)
			seekDelivery = deliveries[head] == 0
		}
	}
	slices.Reverse(revisions)
	return revisions
}

func spreadDelivery(a ledger.Attempt) bool {
	return a.Head != "" && !a.Unchanged &&
		(a.Rewrote() && a.From != a.Head || a.Outcome == ledger.OutcomeDone && ledger.Writes(a.Role))
}

type spreadJudgment struct {
	attempt int
	id      string
}

// carry maps immutable judgment identifiers to identities on the last head.
// A measured absence retires an identifier, even if the same edit returns.
func (m *spreadMeasurement) carry(ctx context.Context, byHead map[string][]spreadJudgment, first string) (map[spreadJudgment]string, error) {
	carried := map[spreadJudgment]string{}
	current := m.o.PR.Head.SHA
	if first == current {
		// These judgments already use the PR head's identifiers. Filing can
		// check them against the squash without recovering its source branch.
		for _, judgment := range byHead[current] {
			carried[judgment] = judgment.id
		}
		return carried, nil
	}
	var previous spread.Head
	for step, revision := range spreadRevisions(m.o.Ledger.Attempts, first, current) {
		head, err := m.measure(ctx, revision)
		if err != nil {
			return nil, err
		}
		if head.Revision != "" && len(carried) > 0 {
			var matches map[string]string
			known, present := spreadIDs(previous), spreadIDs(head)
			if len(known) > 0 && len(present) > 0 {
				translation, err := spread.ReadTreeTranslation(m.s.git.LiteralMirrorGit(ctx), previous.Revision, revision, m.s.config().Architecture.Classify)
				if err != nil {
					return nil, err
				}
				matches = spread.MatchHead(previous, head, translation)
				if m.translations != nil && previous.Revision != revision {
					m.translations[previous.Revision] = translation
				}
			}
			for judgment, id := range carried {
				switch {
				case matches[id] != "":
					carried[judgment] = matches[id]
				case !known[id] && present[id]:
					// A missing tree or a legacy measurement can only
					// support equality at the next available head.
				default:
					delete(carried, judgment)
				}
			}
		}
		for _, judgment := range byHead[revision] {
			carried[judgment] = judgment.id
		}
		for _, id := range m.nitSettled(head) {
			// Negative indexes distinguish implicit nit exclusions from
			// recorded judgments, whose keys can select a filing.
			carried[spreadJudgment{-1 - step, id}] = id
		}
		previous = head
	}
	return carried, nil
}

func spreadIDs(head spread.Head) map[string]bool {
	ids := make(map[string]bool, len(head.Identities))
	for _, identity := range head.Identities {
		ids[identity.ID] = true
	}
	return ids
}

// A nit delivery settles the author identities it leaves on its head
// without creating a judgment or a filing.
func (m *spreadMeasurement) nitSettled(head spread.Head) []string {
	if !m.accounts || m.o.Ledger.NitDelivery(head.Revision) == nil {
		return nil
	}
	var ids []string
	for _, identity := range head.Identities {
		if identity.Kind == spread.AuthorDecision {
			ids = append(ids, identity.ID)
		}
	}
	return ids
}

func (m *spreadMeasurement) pending(ctx context.Context, head spread.Head) (spread.Head, error) {
	byHead := map[string][]spreadJudgment{}
	var first string
	settled := map[string]bool{}
	for i, a := range m.o.Ledger.Attempts {
		if a.PR != m.o.PR.Number || a.Outcome == ledger.OutcomeMore || len(a.SpreadCandidates) == 0 {
			continue
		}
		for _, c := range a.SpreadCandidates {
			if a.Head == head.Revision {
				settled[c.ID] = true
			} else {
				byHead[a.Head] = append(byHead[a.Head], spreadJudgment{i, c.ID})
				if first == "" {
					first = a.Head
				}
			}
		}
	}
	for _, id := range m.nitSettled(head) {
		settled[id] = true
	}
	head.Candidates = slices.DeleteFunc(slices.Clone(head.Candidates), func(c spread.Candidate) bool { return settled[c.ID] })
	if len(head.Candidates) == 0 || first == "" {
		return head, nil
	}
	carried, err := m.carry(ctx, byHead, first)
	if err != nil {
		return spread.Head{}, err
	}
	for _, id := range carried {
		settled[id] = true
	}
	head.Candidates = slices.DeleteFunc(head.Candidates, func(c spread.Candidate) bool { return settled[c.ID] })
	return head, nil
}

// revision syncs branches once and fetches the PR ref if needed
// while the PR head is missing. The head brings its ancestors with it, and a
// rewritten head missing from the mirror is on neither ref we fetch.
func (s *Heads) revision(ctx context.Context, o issue.Snapshot, rev string, synced *bool) (bool, error) {
	found := s.git.HasCommit(ctx, rev)
	head := o.PR.Head.SHA
	if !found && !*synced && !s.git.HasCommit(ctx, head) {
		if err := s.git.Sync(ctx); err != nil {
			return false, err
		}
		*synced = true
		if !s.git.HasCommit(ctx, head) {
			// Fetching the PR ref is safe to repeat. Check the pinned
			// revision below in case the observed head has changed.
			ref := fmt.Sprintf("refs/pull/%d/head", o.PR.Number)
			if _, err := s.git.Git(ctx, s.git.Mirror(), nil, "fetch", "--no-write-fetch-head", "origin", ref); err != nil {
				return false, err
			}
		}
		found = s.git.HasCommit(ctx, rev)
	}
	if !found && rev == head {
		return false, fmt.Errorf("PR head %s is missing after fetching PR #%d", rev, o.PR.Number)
	}
	if !found {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	return found, nil
}
