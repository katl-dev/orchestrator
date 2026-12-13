package apitransport

import (
	"fmt"
	"regexp"
	"strconv"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"google.golang.org/protobuf/proto"
)

// MaxLeaseFilesSize leaves room in a sync reply for the brief and other fields.
const MaxLeaseFilesSize = 512 << 10

// Lease files are published under their exact names, which must fit ext4.
const maxLeaseFileNameBytes = 255

const (
	checkLogPrefix = "check-"
	checkLogSuffix = ".log"
)

var checkLogPattern = regexp.MustCompile("^" + checkLogPrefix + `[0-9]+` + regexp.QuoteMeta(checkLogSuffix) + "$")

// CheckLogName is the name reserved for the runner's check log for a round.
func CheckLogName(round int64) string {
	return checkLogPrefix + strconv.FormatInt(round, 10) + checkLogSuffix
}

// LeaseFilesSize counts names, contents and protobuf framing in a lease.
func LeaseFilesSize(files map[string][]byte) int {
	return proto.Size(&apiv1.Lease{Files: files})
}

// ValidateLeaseFiles checks the names and encoded size of a lease's input files.
func ValidateLeaseFiles(files map[string][]byte) error {
	for name := range files {
		if !ValidPathComponent(name) {
			return fmt.Errorf("invalid lease file name %q", name)
		}
		if len(name) > maxLeaseFileNameBytes {
			return fmt.Errorf("invalid lease file name %q: %d bytes exceeds the %d byte limit", name, len(name), maxLeaseFileNameBytes)
		}
		if checkLogPattern.MatchString(name) {
			return fmt.Errorf("lease file name %q is reserved for a check log", name)
		}
	}
	if size := LeaseFilesSize(files); size > MaxLeaseFilesSize {
		return fmt.Errorf("lease files encode to %d bytes, over the %d byte limit", size, MaxLeaseFilesSize)
	}
	return nil
}
