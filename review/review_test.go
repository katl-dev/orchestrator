package review

import (
	"reflect"
	"testing"

	"github.com/katl-dev/orchestrator/field"
)

func TestDecide(t *testing.T) {
	sites := []field.Location{location(t, "other.go")}
	tests := []struct {
		name  string
		facts Facts
		want  Decision
	}{
		{
			"structure before nit",
			Facts{Question: QuestionStructure, Origin: Change, Trigger: Ordinary, Consequence: Cosmetic},
			Decision{Disposition: Structure, Rule: 0},
		},
		{
			"cosmetic",
			Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: Cosmetic},
			Decision{Disposition: Nit, Rule: 1},
		},
		{
			"nit before architecture follow-up",
			Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: Cosmetic, Elsewhere: sites},
			Decision{Disposition: Nit, Rule: 1},
		},
		{
			"confirmed sites before defect block",
			Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: WrongResult, Elsewhere: sites},
			Decision{Disposition: ArchitectureFollowUp, Rule: 2},
		},
		{
			"confirmed sites before Done-when block",
			Facts{Question: DoneWhen, Origin: Change, Trigger: Ordinary, Consequence: WrongResult, Elsewhere: sites},
			Decision{Disposition: ArchitectureFollowUp, Rule: 2},
		},
		{
			"confirmed sites before operator follow-up",
			Facts{Question: Defect, Origin: Change, Trigger: Operator, Consequence: WrongResult, Elsewhere: sites},
			Decision{Disposition: ArchitectureFollowUp, Rule: 2},
		},
		{
			"operator before Done-when block",
			Facts{Question: DoneWhen, Origin: Change, Trigger: Operator, Consequence: WrongResult},
			Decision{Disposition: FollowUp, Rule: 3},
		},
		{
			"coinciding before Done-when block",
			Facts{Question: DoneWhen, Origin: Change, Trigger: Coinciding, Consequence: WrongResult},
			Decision{Disposition: FollowUp, Rule: 3},
		},
		{
			"operator before diagnostics",
			Facts{Question: Rule, Origin: Change, Trigger: Operator, Consequence: Diagnostics},
			Decision{Disposition: FollowUp, Rule: 3},
		},
		{
			"weak test before main origin and rule block",
			Facts{Question: Rule, Origin: Main, Trigger: Ordinary, Consequence: WeakTest},
			Decision{Disposition: FollowUp, Rule: 4},
		},
		{
			"diagnostics before rule block",
			Facts{Question: Rule, Origin: Change, Trigger: Ordinary, Consequence: Diagnostics},
			Decision{Disposition: FollowUp, Rule: 4},
		},
		{
			"defect on main",
			Facts{Question: Defect, Origin: Main, Trigger: Ordinary, Consequence: WrongResult},
			Decision{Disposition: FollowUp, Rule: 5},
		},
		{
			"main origin before rule block",
			Facts{Question: Rule, Origin: Main, Trigger: Ordinary, Consequence: WrongResult},
			Decision{Disposition: FollowUp, Rule: 5},
		},
		{
			"Done-when failure on main",
			Facts{Question: DoneWhen, Origin: Main, Trigger: Ordinary, Consequence: WrongResult},
			Decision{Disposition: Block, Rule: 6},
		},
		{
			"Done-when failure with trigger none",
			Facts{Question: DoneWhen, Origin: Change, Trigger: None, Consequence: WrongResult},
			Decision{Disposition: Block, Rule: 6},
		},
		{
			"rule block before blocking consequence",
			Facts{Question: Rule, Origin: Change, Trigger: Ordinary, Consequence: WrongResult},
			Decision{Disposition: Block, Rule: 6},
		},
		{
			"378 fragment regex",
			Facts{Question: Defect, Origin: Change, Trigger: Untrusted, Consequence: WrongResult},
			Decision{Disposition: Block, Rule: 7},
		},
		{
			"C#8 refusal",
			Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: SpuriousRefusal},
			Decision{Disposition: Block, Rule: 7},
		},
		{
			"ordinary with other consequence",
			Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: Other},
			Decision{Disposition: FollowUp, Rule: 8},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Decide(tt.facts); got != tt.want {
				t.Errorf("Decide(%+v) = %+v, want %+v", tt.facts, got, tt.want)
			}
		})
	}
}

func TestDecideBlockingConsequencesRequireAReachableTrigger(t *testing.T) {
	for _, question := range []Question{Defect, Contract} {
		for _, consequence := range []Consequence{WrongResult, CrashOrHang, DataLoss, UnsafeRepeat, SpuriousRefusal} {
			t.Run(string(question)+"/"+string(consequence), func(t *testing.T) {
				tests := []struct {
					trigger Trigger
					want    Decision
				}{
					{Ordinary, Decision{Disposition: Block, Rule: 7}},
					{Untrusted, Decision{Disposition: Block, Rule: 7}},
					{None, Decision{Disposition: FollowUp, Rule: 8}},
				}
				for _, tt := range tests {
					facts := Facts{Question: question, Origin: Change, Trigger: tt.trigger, Consequence: consequence}
					if got := Decide(facts); got != tt.want {
						t.Errorf("Decide(%+v) = %+v, want %+v", facts, got, tt.want)
					}
				}
			})
		}
	}
}

func TestLaterRound(t *testing.T) {
	block := Decision{Disposition: Block, Rule: 7}
	followUp := Decision{Disposition: FollowUp, Rule: 3}
	tests := []struct {
		name         string
		initial      Decision
		origin       Origin
		carriesBlock bool
		added        Added
		want         Decision
	}{
		{"new block off added lines", block, Change, false, OffAddedLines, Decision{Disposition: FollowUp, Rule: 7, Capped: true}},
		{"unreadable diff", block, Change, false, DiffUnreadable, block},
		{"carries an earlier block", block, Change, true, OffAddedLines, block},
		{"carries an earlier follow-up", block, Change, false, OffAddedLines, Decision{Disposition: FollowUp, Rule: 7, Capped: true}},
		{"on an added line", block, Change, false, OnAddedLine, block},
		{"same failure after a move", block, Change, false, Relocated, Decision{Disposition: FollowUp, Rule: 7, Capped: true}},
		{"moves an earlier block", block, Change, true, Relocated, block},
		{"already a follow-up", followUp, Change, false, OffAddedLines, followUp},
		{"main outside the change", block, Main, false, OutsideChange, Decision{Disposition: FollowUp, Rule: 7, Capped: true}},
		{"change outside its own diff", block, Change, false, OutsideChange, block},
		{"main outside the change carrying a block", block, Main, true, OutsideChange, block},
		{"main on a line added by the change", block, Main, false, OnAddedLine, block},
		{"main with an unreadable diff", block, Main, false, DiffUnreadable, block},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LaterRound(tt.initial, tt.origin, tt.carriesBlock, tt.added); got != tt.want {
				t.Errorf("LaterRound() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestJudge(t *testing.T) {
	sites := []field.Location{location(t, "other.go"), location(t, "third.go")}
	block := Decision{Disposition: Block, Rule: 7}
	operatorFollowUp := Decision{Disposition: FollowUp, Rule: 3}
	architecture := Decision{Disposition: ArchitectureFollowUp, Rule: 2}
	nit := Decision{Disposition: Nit, Rule: 1}
	tests := []struct {
		name       string
		finder     Facts
		check      Check
		want       Judgement
		overturned bool
	}{
		{
			name:   "verification overturns block",
			finder: Facts{Question: Defect, Origin: Change, Trigger: Untrusted, Consequence: WrongResult},
			check:  Check{Origin: Change, Trigger: Operator, Consequence: WrongResult},
			want: Judgement{
				Verified: Facts{Question: Defect, Origin: Change, Trigger: Operator, Consequence: WrongResult},
				Reported: block,
				Decided:  operatorFollowUp,
			},
			overturned: true,
		},
		{
			name:   "verification introduces block",
			finder: Facts{Question: Defect, Origin: Change, Trigger: Operator, Consequence: WrongResult},
			check:  Check{Origin: Change, Trigger: Untrusted, Consequence: WrongResult},
			want: Judgement{
				Verified: Facts{Question: Defect, Origin: Change, Trigger: Untrusted, Consequence: WrongResult},
				Reported: operatorFollowUp,
				Decided:  block,
			},
		},
		{
			name:   "unconfirmed sites are dropped",
			finder: Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: WrongResult, Elsewhere: sites},
			check:  Check{Origin: Change, Trigger: Ordinary, Consequence: WrongResult},
			want: Judgement{
				Verified: Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: WrongResult},
				Reported: architecture,
				Decided:  block,
			},
		},
		{
			name:   "correction away from cosmetic removes nit and keeps only confirmed sites",
			finder: Facts{Question: Contract, Origin: Main, Trigger: None, Consequence: Cosmetic, Elsewhere: sites},
			check:  Check{Origin: Change, Trigger: Ordinary, Consequence: UnsafeRepeat, Confirmed: sites[1:]},
			want: Judgement{
				Verified: Facts{Question: Contract, Origin: Change, Trigger: Ordinary, Consequence: UnsafeRepeat, Elsewhere: sites[1:]},
				Reported: nit,
				Decided:  architecture,
			},
		},
		{
			name:   "correction to cosmetic makes a nit",
			finder: Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: WrongResult},
			check:  Check{Origin: Change, Trigger: Ordinary, Consequence: Cosmetic},
			want: Judgement{
				Verified: Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: Cosmetic},
				Reported: block,
				Decided:  nit,
			},
			overturned: true,
		},
		{
			name:   "block confirmed",
			finder: Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: WrongResult},
			check:  Check{Origin: Change, Trigger: Ordinary, Consequence: WrongResult},
			want: Judgement{
				Verified: Facts{Question: Defect, Origin: Change, Trigger: Ordinary, Consequence: WrongResult},
				Reported: block,
				Decided:  block,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Judge(tt.finder, tt.check)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Judge() = %+v, want %+v", got, tt.want)
			}
			if overturned := got.Overturned(); overturned != tt.overturned {
				t.Errorf("Overturned() = %t, want %t", overturned, tt.overturned)
			}
		})
	}
}

func TestVerdictOf(t *testing.T) {
	tests := []struct {
		name         string
		dispositions []Disposition
		openDecision bool
		want         Verdict
	}{
		{"open decision without a block", []Disposition{FollowUp}, true, Approve},
		{"block and open decision", []Disposition{ArchitectureFollowUp, Block}, true, Design},
		{"block alone", []Disposition{Block}, false, Changes},
		{"only follow-ups and nits", []Disposition{FollowUp, Nit}, false, Approve},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := VerdictOf(tt.dispositions, tt.openDecision); got != tt.want {
				t.Errorf("VerdictOf(%v, %t) = %q, want %q", tt.dispositions, tt.openDecision, got, tt.want)
			}
		})
	}
}

func location(t *testing.T, path string) field.Location {
	t.Helper()
	site, err := field.NewLocation(path, 1, func(name string) (int, bool) { return 1, name == path })
	if err != nil {
		t.Fatal(err)
	}
	return site
}
