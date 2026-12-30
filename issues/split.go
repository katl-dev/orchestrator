package issues

import (
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/field"
)

const (
	NestingLimit   = 8 // Nesting depth in edges from the root.
	MaxSplitGroups = RelationLimit / 2
)

// SplitGroup names a new child epic and the existing members to move into it.
type SplitGroup struct {
	Key     string `json:"key"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Members []int  `json:"members"`
}

// SplitMember supplies the current observation of a listed direct child.
type SplitMember struct {
	Issue  IssueRef
	Parent IssueRef
	Closed bool
	// Movable is false for every held, skipped, excluded or otherwise
	// ineligible issue. Being closed alone does not make a member ineligible.
	Movable bool
	// SubtreeDepth counts edges to the deepest descendant (zero for a leaf).
	SubtreeDepth int
}

// SplitSnapshot supplies the facts for checking a proposed split before any
// write. EpicPath is the complete ancestry, from the root through the epic
// being split. Members includes every direct relation, even foreign or closed
// children, and Parent is each child's currently observed parent.
type SplitSnapshot struct {
	EpicPath        []IssueRef
	Members         []SplitMember
	Home            int // Filing's home issue in the epic's repository.
	PendingChild    IssueRef
	RequiredSection string
	BatchCap        int
	// ChildLimit is how many sub-issues an epic holds, or zero for RelationLimit.
	ChildLimit int `json:",omitempty"`
}

// SplitMove identifies an existing child, its old parent and its intended
// parent by temporary group key, before the new epic has an issue number.
type SplitMove struct {
	Child     IssueRef
	OldParent IssueRef
	GroupKey  string
}

type SplitPlan struct {
	Moves       []SplitMove
	FreedPlaces int
}

// ValidateSplitGroups checks the result independently of the tracker snapshot.
// A zero cap uses the template's maximum; a filing supplies its configured cap.
func ValidateSplitGroups(groups []SplitGroup, cap int) error {
	if cap == 0 || cap > MaxSplitGroups {
		cap = MaxSplitGroups
	}
	if len(groups) == 0 || len(groups) > cap {
		return fmt.Errorf("expected between 1 and %d split groups", cap)
	}
	keys := make(map[string]bool, len(groups))
	members := make(map[int]bool)
	for _, group := range groups {
		if !ValidDraftKey(group.Key) || keys[group.Key] {
			return fmt.Errorf("invalid or repeated split group key %q", group.Key)
		}
		keys[group.Key] = true
		if _, err := field.NewLine(group.Title, field.LineCap); err != nil {
			return fmt.Errorf("group %q title: %w", group.Key, err)
		}
		if strings.TrimSpace(group.Title) == "" {
			return fmt.Errorf("group %q needs a title", group.Key)
		}
		if _, err := field.NewProse(group.Body, field.ProseCap); err != nil {
			return fmt.Errorf("group %q body: %w", group.Key, err)
		}
		if strings.TrimSpace(group.Body) == "" {
			return fmt.Errorf("group %q needs a body", group.Key)
		}
		if len(group.Members) < 2 || len(group.Members) > RelationLimit {
			return fmt.Errorf("group %q must have between 2 and %d members", group.Key, RelationLimit)
		}
		for _, number := range group.Members {
			if number <= 0 || members[number] {
				return fmt.Errorf("invalid or repeated split member #%d", number)
			}
			members[number] = true
		}
	}
	return nil
}

// ValidateEpicSplit returns the moves to checkpoint before making space for
// the pending child. All new groups have the full epic as their intended
// parent. No new issue number or mutation is needed to validate this plan.
func ValidateEpicSplit(snapshot SplitSnapshot, groups []SplitGroup) (SplitPlan, error) {
	if err := ValidateSplitGroups(groups, snapshot.BatchCap); err != nil {
		return SplitPlan{}, err
	}
	if len(snapshot.EpicPath) == 0 || len(snapshot.EpicPath) > NestingLimit+1 {
		return SplitPlan{}, fmt.Errorf("invalid epic ancestry depth")
	}
	epic := snapshot.EpicPath[len(snapshot.EpicPath)-1]
	// The path must be acyclic. Inserting a fresh group cannot create a
	// cycle unless a moved child already appears in the epic's ancestry.
	for i, ancestor := range snapshot.EpicPath {
		if ancestor.Number <= 0 || ancestor.Repository == "" ||
			slices.ContainsFunc(snapshot.EpicPath[:i], ancestor.same) {
			return SplitPlan{}, fmt.Errorf("invalid or cyclic epic ancestry")
		}
	}
	if snapshot.PendingChild.Number <= 0 || !strings.EqualFold(snapshot.PendingChild.Repository, epic.Repository) ||
		slices.ContainsFunc(snapshot.EpicPath, snapshot.PendingChild.same) {
		return SplitPlan{}, fmt.Errorf("invalid or cyclic pending placement")
	}
	local := make(map[int]SplitMember)
	for _, member := range snapshot.Members {
		if strings.EqualFold(member.Issue.Repository, epic.Repository) {
			if _, exists := local[member.Issue.Number]; exists {
				return SplitPlan{}, fmt.Errorf("duplicate direct relation for #%d", member.Issue.Number)
			}
			local[member.Issue.Number] = member
		}
	}
	if _, exists := local[snapshot.PendingChild.Number]; exists {
		return SplitPlan{}, fmt.Errorf("pending child #%d already has a direct relation", snapshot.PendingChild.Number)
	}

	limit := relationLimit(snapshot.ChildLimit)
	var plan SplitPlan
	for _, group := range groups {
		if len(group.Members) > limit {
			return SplitPlan{}, fmt.Errorf("group %q must have between 2 and %d members", group.Key, limit)
		}
		if snapshot.RequiredSection == "" || !HasSection(group.Body, snapshot.RequiredSection) {
			return SplitPlan{}, fmt.Errorf("group %q needs a nonempty %q section", group.Key, snapshot.RequiredSection)
		}
		for _, number := range group.Members {
			member, exists := local[number]
			if !exists || !member.Parent.same(epic) {
				return SplitPlan{}, fmt.Errorf("#%d is not a current local direct child of #%d", number, epic.Number)
			}
			if number == snapshot.Home || !member.Movable {
				return SplitPlan{}, fmt.Errorf("#%d is ineligible to move", number)
			}
			if slices.ContainsFunc(snapshot.EpicPath, member.Issue.same) {
				return SplitPlan{}, fmt.Errorf("moving #%d would retain an ancestry cycle", number)
			}
			// The new epic adds one edge above the child's existing subtree.
			if member.SubtreeDepth < 0 || member.SubtreeDepth > NestingLimit-len(snapshot.EpicPath)-1 {
				return SplitPlan{}, fmt.Errorf("moving #%d would exceed the nesting limit", number)
			}
			plan.Moves = append(plan.Moves, SplitMove{Child: member.Issue, OldParent: member.Parent, GroupKey: group.Key})
		}
	}
	plan.FreedPlaces = len(plan.Moves) - len(groups)
	if plan.FreedPlaces < 1 || len(snapshot.Members)-plan.FreedPlaces >= limit {
		return SplitPlan{}, fmt.Errorf("split must free a place for the pending child")
	}
	return plan, nil
}
