package github

import "testing"

func TestConflicts(t *testing.T) {
	no, yes := false, true
	tests := []struct {
		mergeable *bool
		state     string
		want      bool
	}{
		{nil, "unknown", false}, // GitHub has not computed it yet
		{&yes, "clean", false},
		{&yes, "behind", false},
		{&no, "dirty", true},
	}
	for _, tt := range tests {
		p := &PR{Mergeable: tt.mergeable, MergeableState: tt.state}
		if got := p.Conflicts(); got != tt.want {
			t.Errorf("mergeable=%v state=%s: got %v", tt.mergeable, tt.state, got)
		}
	}
}
