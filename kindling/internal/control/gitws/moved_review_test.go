package gitws_test

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
)

// A review's cap counts the lines added since the reviewed head, which a rebase
// has left behind. Rejects an ancestry check, which hides the diff, and a diff
// with context, which counts unchanged lines as added.
func TestChangesSinceARebasedAwayHead(t *testing.T) {
	r := gitwstest.NewRepo(t)
	reviewed := r.Commit("change", map[string]string{"a.txt": "one\ntwo\nthree\nfour\n"}, "first")
	r.Fetch()
	r.Commit("main", map[string]string{"c.txt": "c\n"}, "main moves")
	r.Run(r.Origin, "checkout", "-q", "change")
	r.Run(r.Origin, "rebase", "-q", "main")
	r.Run(r.Origin, "checkout", "-q", "main")
	head := r.Commit("change", map[string]string{"a.txt": "one\nTWO\nthree\nfour\n"}, "fix")
	r.Fetch()
	work, err := r.WS.Checkout(t.Context(), 7, head)
	if err != nil {
		t.Fatal(err)
	}

	diff, err := r.WS.ChangesSince(t.Context(), work, reviewed)

	want := map[string]map[int]bool{"a.txt": {2: true}, "c.txt": {1: true}}
	if got := gitws.AddedLines(diff); err != nil || !maps.EqualFunc(got, want, maps.Equal) {
		t.Errorf("added = %v, %v; want %v", got, err, want)
	}
}

// A committed symlink reads as no file. Rejects following it out of the tree.
func TestBlobLinesDoNotFollowASymlink(t *testing.T) {
	r := gitwstest.NewRepo(t)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("line 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(r.Origin, "link.txt")); err != nil {
		t.Fatal(err)
	}
	head := r.Commit("main", nil, "link")
	r.Fetch()

	lines, ok, err := r.WS.BlobLines(t.Context(), head, "link.txt")

	if err != nil || ok || lines != nil {
		t.Errorf("lines = %q, %t, %v; want no file", lines, ok, err)
	}
}
