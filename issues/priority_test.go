package issues

import (
	"slices"
	"testing"
)

func TestPriority(t *testing.T) {
	p := Priority{Field: "Priority", Options: []string{"p0", "p1", "p2", "p3"}}
	for _, tc := range []struct {
		option string
		rank   int
	}{
		{"p0", 4},
		{"P1", 3},
		{"p2", 2},
		{"p3", 1},
		{"", 0},
		{"other", 0},
	} {
		if got := p.Rank(tc.option); got != tc.rank {
			t.Errorf("rank of %q = %d, want %d", tc.option, got, tc.rank)
		}
	}
	if p.TopRank() != 4 || p.Option(1) != "p0" || p.Option(4) != "p3" || p.Option(0) != "" || p.Option(5) != "" {
		t.Errorf("wrong top rank or positional options for %+v", p)
	}
	if got := p.FoundWorkOption(); got != "p3" {
		t.Errorf("default found work = %q, want p3", got)
	}
	p.FoundWork = "P2"
	if got := p.FoundWorkOption(); got != "p2" {
		t.Errorf("explicit found work = %q, want p2", got)
	}
	p.FoundWork = ""
	p.Options = p.Options[:1]
	if got := p.FoundWorkOption(); got != "" {
		t.Errorf("found work with only top priority = %q, want none", got)
	}
}

// Reject taking the field's order as configuration or treating additional
// options as a fault. Missing configured options must still be reported.
func TestPriorityCheckFields(t *testing.T) {
	p := Priority{Field: "Priority", Options: []string{"p0", "p1", "p2"}}
	fields := []SingleSelectField{
		{Name: "Other", Options: []string{"p0", "p1", "p2"}},
		{Name: "Priority", Options: []string{"other", "P2", "p1", "p0"}},
	}
	unlisted, err := p.CheckFields(fields, true)
	if err != nil || !slices.Equal(unlisted, []string{"other"}) {
		t.Fatalf("field check = %v, %v, want other and no fault", unlisted, err)
	}
	fields[1].Options = fields[1].Options[:3]
	unlisted, err = p.CheckFields(fields, true)
	if err == nil || !slices.Equal(unlisted, []string{"other"}) {
		t.Fatalf("incomplete field check = %v, %v, want other and a fault", unlisted, err)
	}
}
