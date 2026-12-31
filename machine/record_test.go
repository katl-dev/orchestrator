package machine

import (
	"bytes"
	"testing"
)

// Reject an unstable encoding or a digest that ignores a fact or the host-tool search order.
func TestRecordDigestIncludesEveryFact(t *testing.T) {
	original := Record{
		Runner:          "a",
		Version:         "build-1",
		NixVersion:      "2.34",
		NixSystem:       "x86_64-linux",
		Kernel:          "6.12",
		CPU:             "CPU A",
		Cores:           8,
		KVM:             "usable",
		CacheFilesystem: "0x9123683e",
		HostPath:        []string{"/usr/local/bin", "/usr/bin"},
	}
	encoded := original.Encode()
	if !bytes.Equal(encoded, original.Encode()) {
		t.Fatal("repeated encoding changed the bytes")
	}
	digest := Digest(encoded)
	for name, change := range map[string]func(*Record){
		"runner":           func(r *Record) { r.Runner = "b" },
		"version":          func(r *Record) { r.Version = "build-2" },
		"Nix version":      func(r *Record) { r.NixVersion = "2.35" },
		"Nix system":       func(r *Record) { r.NixSystem = "aarch64-linux" },
		"kernel":           func(r *Record) { r.Kernel = "6.13" },
		"CPU":              func(r *Record) { r.CPU = "CPU B" },
		"cores":            func(r *Record) { r.Cores = 9 },
		"KVM":              func(r *Record) { r.KVM = "unusable" },
		"cache filesystem": func(r *Record) { r.CacheFilesystem = "0xef53" },
		"host path order":  func(r *Record) { r.HostPath = []string{r.HostPath[1], r.HostPath[0]} },
	} {
		updated := original
		change(&updated)
		if Digest(updated.Encode()) == digest {
			t.Errorf("changing %s did not change the digest", name)
		}
	}
}
