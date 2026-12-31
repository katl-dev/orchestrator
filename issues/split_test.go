package issues

import (
	"fmt"
	"strings"
	"testing"
)

func splitIssue(number int) IssueRef {
	return IssueRef{Number: number, Repository: "owner/repo"}
}

func splitFixture() (SplitSnapshot, []SplitGroup) {
	epic := splitIssue(1)
	snapshot := SplitSnapshot{
		EpicPath:        []IssueRef{epic},
		Home:            100,
		PendingChild:    splitIssue(102),
		RequiredSection: "Outcome",
		BatchCap:        20,
	}
	for n := 2; n <= 101; n++ {
		snapshot.Members = append(snapshot.Members, SplitMember{
			Issue:   splitIssue(n),
			Parent:  epic,
			Closed:  n%2 == 0,
			Movable: true,
		})
	}
	groups := []SplitGroup{
		{Key: "build", Title: "Build", Body: "**Outcome:** Builds work.", Members: []int{2, 3, 4, 5, 6, 7}},
		{Key: "run", Title: "Run", Body: "**Outcome:** Runs work.", Members: []int{8, 9, 10, 11, 12, 13}},
	}
	return snapshot, groups
}

// Reject counting open relations alone or checking capacity before identity.
func TestRelationCapacity(t *testing.T) {
	snapshot, _ := splitFixture()
	var relations []IssueRef
	for _, member := range snapshot.Members {
		relations = append(relations, member.Issue)
	}
	existing := IssueRef{Number: 2, Repository: "Owner/Repo"}
	for _, tc := range []struct {
		name          string
		relations     []IssueRef
		requested     IssueRef
		settled, fits bool
	}{
		{"100th fits", relations[:99], snapshot.PendingChild, false, true},
		{"101st refuses", relations, snapshot.PendingChild, false, false},
		{"existing closed at limit", relations, existing, true, true},
		{"same number foreign", relations, IssueRef{Number: 2, Repository: "other/repo"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled, fits := RelationCapacity(tc.relations, tc.requested, 0)
			if settled != tc.settled || fits != tc.fits {
				t.Fatalf("settled=%t fits=%t, want %t %t", settled, fits, tc.settled, tc.fits)
			}
		})
	}
}

// Reject moving only open members, forgetting the places taken by new epics,
// or omitting the old parents needed to check each write.
func TestValidateEpicSplit(t *testing.T) {
	snapshot, groups := splitFixture()
	// An excluded child and a foreign child with the same issue number as
	// a moved local child both remain in the original epic.
	snapshot.Members[98].Movable = false
	snapshot.Members[99].Issue = IssueRef{Number: 2, Repository: "other/repo"}
	plan, err := ValidateEpicSplit(snapshot, groups)
	if err != nil {
		t.Fatal(err)
	}
	if plan.FreedPlaces != 10 || len(plan.Moves) != 12 {
		t.Fatalf("plan = %+v, want twelve moves and ten places", plan)
	}
	index := 0
	for _, group := range groups {
		for _, n := range group.Members {
			want := SplitMove{Child: splitIssue(n), OldParent: splitIssue(1), GroupKey: group.Key}
			if plan.Moves[index] != want {
				t.Errorf("move %d = %+v, want %+v", index, plan.Moves[index], want)
			}
			index++
		}
	}
}

// Reject unsafe or ineffective splits before the controller sees any moves.
func TestValidateEpicSplitRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*SplitSnapshot, []SplitGroup)
		want string
	}{
		{"repeated key", func(_ *SplitSnapshot, g []SplitGroup) { g[1].Key = g[0].Key }, "key"},
		{"invalid key", func(_ *SplitSnapshot, g []SplitGroup) { g[0].Key = "Bad--key" }, "key"},
		{"repeated member", func(_ *SplitSnapshot, g []SplitGroup) { g[1].Members[0] = 2 }, "repeated"},
		{"foreign member", func(s *SplitSnapshot, _ []SplitGroup) { s.Members[0].Issue.Repository = "elsewhere/repo" }, "local direct child"},
		{"unlisted member", func(_ *SplitSnapshot, g []SplitGroup) { g[0].Members[0] = 200 }, "local direct child"},
		{"held", func(s *SplitSnapshot, _ []SplitGroup) { s.Members[0].Movable = false }, "ineligible"},
		{"skipped", func(s *SplitSnapshot, _ []SplitGroup) { s.Members[1].Movable = false }, "ineligible"},
		{"home", func(s *SplitSnapshot, _ []SplitGroup) { s.Home = 2 }, "ineligible"},
		{"stale parent", func(s *SplitSnapshot, _ []SplitGroup) { s.Members[0].Parent = splitIssue(15) }, "direct child"},
		{"foreign parent with same number", func(s *SplitSnapshot, _ []SplitGroup) { s.Members[0].Parent.Repository = "other/repo" }, "direct child"},
		{"missing outcome", func(_ *SplitSnapshot, g []SplitGroup) { g[0].Body = "Some work." }, "section"},
		{"empty outcome", func(_ *SplitSnapshot, g []SplitGroup) { g[0].Body = "**Outcome:**" }, "section"},
		{"wrong outcome", func(_ *SplitSnapshot, g []SplitGroup) { g[0].Body = "**Done when:** It works." }, "section"},
		{"deep subtree", func(s *SplitSnapshot, _ []SplitGroup) { s.Members[0].SubtreeDepth = NestingLimit - 1 }, "nesting"},
		{
			"deep epic",
			func(s *SplitSnapshot, _ []SplitGroup) {
				for n := 200; n < 200+NestingLimit-1; n++ {
					s.EpicPath = append([]IssueRef{splitIssue(n)}, s.EpicPath...)
				}
			},
			"nesting",
		},
		{"ancestry cycle", func(s *SplitSnapshot, _ []SplitGroup) { s.EpicPath = append([]IssueRef{splitIssue(2)}, s.EpicPath...) }, "cycle"},
		{"cyclic ancestors", func(s *SplitSnapshot, _ []SplitGroup) { s.EpicPath = append([]IssueRef{splitIssue(1)}, s.EpicPath...) }, "cyclic"},
		{"pending cycle", func(s *SplitSnapshot, _ []SplitGroup) { s.EpicPath = append([]IssueRef{s.PendingChild}, s.EpicPath...) }, "cyclic"},
		{"batch cap", func(s *SplitSnapshot, _ []SplitGroup) { s.BatchCap = 1 }, "split groups"},
		{
			"no freed place",
			func(_ *SplitSnapshot, g []SplitGroup) {
				g[0].Members = []int{2}
				g[1].Members = []int{8}
			},
			"between 2",
		}, // One-member groups would occupy as many places as they free.
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, groups := splitFixture()
			tc.edit(&snapshot, groups)
			plan, err := ValidateEpicSplit(snapshot, groups)
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(plan.Moves) != 0 {
				t.Fatalf("plan = %+v, error = %v, want refusal containing %q", plan, err, tc.want)
			}
		})
	}
}

func TestValidateEpicSplitDepthBoundary(t *testing.T) {
	snapshot, groups := splitFixture()
	snapshot.Members[0].SubtreeDepth = NestingLimit - 2
	if _, err := ValidateEpicSplit(snapshot, groups); err != nil {
		t.Fatal(err)
	}
}

func TestValidateSplitGroupsBounds(t *testing.T) {
	_, groups := splitFixture()
	groups[0].Members = nil
	for n := 1; n <= RelationLimit+1; n++ {
		groups[0].Members = append(groups[0].Members, n)
	}
	if err := ValidateSplitGroups(groups[:1], 20); err == nil {
		t.Fatal("accepted a group exceeding relation capacity")
	}
	var tooMany []SplitGroup
	for i := range MaxSplitGroups + 1 {
		tooMany = append(tooMany, SplitGroup{Key: fmt.Sprintf("group-%d", i), Title: "Group", Body: "Body", Members: []int{2*i + 1, 2*i + 2}})
	}
	if err := ValidateSplitGroups(tooMany, MaxSplitGroups+1); err == nil {
		t.Fatal("accepted more groups than can fit in a split")
	}
}
