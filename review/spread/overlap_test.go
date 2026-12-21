package spread

import "testing"

// Reject path class filtering, ordering by anything but PR age, and treating
// an already queued or behind (direct squash) head as a reason to yield.
func TestOlderReadyOverlap(t *testing.T) {
	facts := Structure{
		Moves:                  []Move{{FromDir: "src", ToDir: "dest"}},
		Splits:                 []Split{{SourceDir: "split", ExtractionDirs: []string{"part"}}},
		PossibleExtractionDirs: []string{"possible", "new"},
	}
	subject := OverlapHead{PR: 10, Head: "move", Base: "main", Ready: true, Movement: facts.MovementDirectories()}
	peer := OverlapHead{PR: 8, Head: "peer", Base: "main", Ready: true}
	for _, dir := range []string{"src", "dest", "split", "part", "possible", "new"} {
		peer.Changed = ChangedDirectories([]ChangedPath{{Path: dir + "/code_test.go", Class: Tests}})
		if got := OlderReadyOverlap(subject, []OverlapHead{peer}, true); got != 8 {
			t.Errorf("%s: got %d, want older peer", dir, got)
		}
	}
	peer.Changed = []string{"src"}
	older := peer
	older.PR = 5
	if got := OlderReadyOverlap(subject, []OverlapHead{peer, older}, true); got != 5 {
		t.Errorf("got %d, want oldest overlap", got)
	}
	peer.Movement = []string{"src"}
	subject.Changed = []string{"src"}
	if OlderReadyOverlap(peer, []OverlapHead{subject}, true) != 0 {
		t.Fatal("older move waits for newer move")
	}
	peer.Behind = true
	if OlderReadyOverlap(subject, []OverlapHead{peer}, true) != 0 ||
		OlderReadyOverlap(subject, []OverlapHead{peer}, false) != 8 {
		t.Fatal("behind peer should qualify only on queue path")
	}
	peer.Queued = true
	if OlderReadyOverlap(subject, []OverlapHead{peer}, false) != 0 {
		t.Fatal("queued peer holds move")
	}
	peer.Queued, peer.Behind = false, false
	peer.Ready = false
	if OlderReadyOverlap(subject, []OverlapHead{peer}, true) != 0 {
		t.Fatal("unready peer holds move")
	}
	peer.Ready = true
	peer.Base = "other"
	if OlderReadyOverlap(subject, []OverlapHead{peer}, true) != 0 {
		t.Fatal("different-base peer holds move")
	}
	peer.Base = "main"
	subject.ReleasePath = true
	if OlderReadyOverlap(subject, []OverlapHead{peer}, true) != 0 {
		t.Fatal("release path yields")
	}
}
