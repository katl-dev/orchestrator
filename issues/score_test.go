package issues

import (
	"encoding/json"
	"os"
	"testing"
)

// corpus is a sample of katl's issues, chosen so that each case below has a
// plausible wrong first match.
func corpus(t *testing.T) map[int]Text {
	t.Helper()
	raw, err := os.ReadFile("testdata/corpus.json")
	if err != nil {
		t.Fatal(err)
	}
	var issues []struct {
		Number int
		Text
	}
	if err := json.Unmarshal(raw, &issues); err != nil {
		t.Fatal(err)
	}
	c := make(map[int]Text, len(issues))
	for _, i := range issues {
		c[i.Number] = i.Text
	}
	return c
}

func TestRank(t *testing.T) {
	c := corpus(t)
	s := NewScorer(c)
	for _, tc := range []struct {
		name   string
		query  Text
		self   int
		first  int
		strong bool
	}{
		{"duplicate above carrier loss", c[862], 862, 805, true},
		{"body only", Text{"Keep the diagnostic", "WaitLibvirtLease in internal/vmtest/libvirt_lease.go discards no DHCP lease when the virsh net-dhcp-leases call is killed. Report the MAC and elapsed timeout."}, 0, 805, true},
		{"related upgrade", c[845], 845, 550, true},
		{"identical siblings", c[664], 664, 663, true},
		{"supersession", c[949], 949, 795, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := s.Rank(tc.query, tc.self)[0]
			if got.Number != tc.first || got.Strong() != tc.strong || got.Score < MatchFloor {
				t.Errorf("highest match = %+v, want #%d strong=%t", got, tc.first, tc.strong)
			}
		})
	}
}

// A query must never match itself, or every saved issue would rank first
// against its own text.
func TestRankExcludesSelf(t *testing.T) {
	c := corpus(t)
	for _, m := range NewScorer(c).Rank(Text{}, 805) {
		if m.Number == 805 {
			t.Fatalf("issue 805 ranked against itself: %+v", m)
		}
	}
}
