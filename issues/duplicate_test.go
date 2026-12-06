package issues

import "testing"

var staleHead = Text{
	Title: "Reject a stale head after a rebase",
	Body:  "the checker reads the ledger and rejects a stale head after a rebase of internal/control/phase.go",
}

// A strong match under the draft's parent is taken though another scores
// higher: an implementation that takes the strongest overall returns #1.
func TestDuplicatePrefersANearMatch(t *testing.T) {
	corpus := map[int]Text{
		1: staleHead,
		2: {Title: "Reject a stale head", Body: "checker ledger head rebase sandbox timeout budget scheduler network harness retries"},
		3: {Title: "Other", Body: "render the status line in the terminal"},
	}
	ranked := NewScorer(corpus).Rank(staleHead, -1)
	if ranked[0].Number != 1 || ranked[1].Number != 2 || !ranked[1].Strong() {
		t.Fatalf("corpus does not give a weaker strong match: %+v", ranked)
	}

	got, ok := Duplicate(staleHead, corpus, func(n int) bool { return n == 2 })
	if !ok || got.Number != 2 {
		t.Errorf("near match: got %+v, %v; want #2", got, ok)
	}
	for name, near := range map[string]func(int) bool{"none near": func(int) bool { return false }, "nil": nil} {
		if got, ok := Duplicate(staleHead, corpus, near); !ok || got.Number != 1 {
			t.Errorf("%s: got %+v, %v; want #1", name, got, ok)
		}
	}
}

// A score between the floors is worth reporting by Rank but is not a duplicate:
// an implementation that matches from MatchFloor takes #1.
func TestDuplicateNeedsAStrongMatch(t *testing.T) {
	corpus := map[int]Text{
		1: {Title: "Stale head", Body: "checker ledger rebase sandbox timeout budget scheduler network harness retries render"},
		2: {Title: "Other", Body: "render the status line in the terminal"},
	}
	m := NewScorer(corpus).Rank(staleHead, -1)[0]
	if m.Number != 1 || m.Score < MatchFloor || m.Score >= StrongFloor {
		t.Fatalf("corpus has no score between the floors: %+v", m)
	}
	if got, ok := Duplicate(staleHead, corpus, func(int) bool { return true }); ok {
		t.Errorf("weak match taken: %+v", got)
	}
}

// An identical title with no body shares no scored term after the stop words,
// so its cosine is below both floors.
func TestDuplicateTakesAnIdenticalText(t *testing.T) {
	text := Text{Title: "Do it"}
	corpus := map[int]Text{4: {Title: " Do   it"}, 5: {Title: "Other thing", Body: "x"}}
	if m := NewScorer(corpus).Rank(text, -1)[0]; m.Score >= MatchFloor {
		t.Fatalf("score %v is not below the floor", m.Score)
	}
	if got, ok := Duplicate(text, corpus, nil); !ok || got.Number != 4 || !got.Identical {
		t.Errorf("got %+v, %v", got, ok)
	}
}

func TestDuplicateOfAnEmptyCorpus(t *testing.T) {
	if got, ok := Duplicate(staleHead, nil, nil); ok {
		t.Errorf("got %+v", got)
	}
}
