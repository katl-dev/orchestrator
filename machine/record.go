// Package machine defines the facts recorded about a runner and their identity.
package machine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Record holds the machine facts that can affect a target command's result.
type Record struct {
	Runner          string   `json:"runner"`
	Version         string   `json:"version"`
	NixVersion      string   `json:"nix_version"`
	NixSystem       string   `json:"nix_system"`
	Kernel          string   `json:"kernel"`
	CPU             string   `json:"cpu"`
	Cores           int      `json:"cores"`
	KVM             string   `json:"kvm"`
	CacheFilesystem string   `json:"cache_filesystem"`
	HostPath        []string `json:"host_path"` // Configured host-tool directories in search order.
}

// Encode returns the canonical JSON, in struct field order.
func (r Record) Encode() []byte {
	// The fields contain only strings, integers and a string slice, so Marshal cannot fail.
	encoded, _ := json.Marshal(r)
	return encoded
}

// Digest names the exact encoded record, including any fields we do not know.
func Digest(encoded []byte) string {
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
