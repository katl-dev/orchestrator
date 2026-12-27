// Package buildidentity identifies the running seter executable by content.
package buildidentity

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
)

const (
	Unknown = "unknown"
	prefix  = "sha256:"
)

var running = sync.OnceValue(func() string {
	if runtime.GOOS == "linux" {
		return read("/proc/self/exe")
	}
	path, err := os.Executable()
	if err != nil {
		return Unknown
	}
	return read(path)
})

// Running reads the executable once per process. In local mode both services
// share this observation. On Linux /proc/self/exe refers to the running inode
// even if an installation has replaced the executable at its original path.
func Running() string { return running() }

func read(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return Unknown
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return Unknown
	}
	return prefix + hex.EncodeToString(hash.Sum(nil))
}

// Valid recognizes only the canonical digest spelling used as fix evidence.
func Valid(value string) bool {
	digest, ok := strings.CutPrefix(value, prefix)
	if !ok || len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// Normalize treats absent, malformed and legacy build identities as unknown.
func Normalize(value string) string {
	if Valid(value) {
		return value
	}
	return Unknown
}
