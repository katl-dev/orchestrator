package buildidentity

import (
	"os"
	"path/filepath"
	"testing"
)

// Reject path, revision and module identities: only executable bytes identify
// the build, even across distinct paths, and failed reads supply no evidence.
func TestExecutableDigest(t *testing.T) {
	const hello = "sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	const world = "sha256:486ea46224d1bb4fb680f34f7c9ad96a8f24ec88be73ea8e5a6c65260e9cb8a7"
	dir := t.TempDir()
	for _, test := range []struct{ name, contents, digest string }{
		{"control-plane", "hello", hello},
		{"local", "hello", hello},
		{"runner", "world", world},
	} {
		path := filepath.Join(dir, test.name)
		if err := os.WriteFile(path, []byte(test.contents), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := read(path); got != test.digest || !Valid(got) {
			t.Fatalf("%s digest = %q, want %q", test.name, got, test.digest)
		}
	}
	for _, path := range []string{dir, filepath.Join(dir, "missing")} {
		if got := read(path); got != Unknown || Valid(got) {
			t.Fatalf("failed executable read = %q", got)
		}
	}
	if got := Running(); !Valid(got) || Running() != got {
		t.Fatalf("running identity = %q", got)
	}
}
