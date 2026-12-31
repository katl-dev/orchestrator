package apitransport

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"

	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/pathname"
)

// MaxLeaseFilesSize caps the files in a single lease.
const MaxLeaseFilesSize = 512 << 10

// CheckReportName identifies a mechanical delivery round's uploaded report.
const CheckReportName = "report.md"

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

// FitLeaseFiles retains the longest common tail within the file cap and, when
// provided, the caller's size check for the enclosing message. It leaves short
// files and any named whole files intact. It changes the map only if every
// nonempty file can retain bytes.
func FitLeaseFiles(files map[string][]byte, fitsMessage func(map[string][]byte) bool, whole ...string) bool {
	fits := func(candidate map[string][]byte) bool {
		return LeaseFilesSize(candidate) <= MaxLeaseFilesSize && (fitsMessage == nil || fitsMessage(candidate))
	}
	if fits(files) {
		return true
	}
	tails := make(map[string][]byte, len(files))
	tooLarge := func(keep int) bool {
		for name, file := range files {
			tails[name] = file
			if !slices.Contains(whole, name) {
				tails[name] = file[max(0, len(file)-keep):]
			}
		}
		return !fits(tails)
	}
	if tooLarge(1) {
		return false
	}
	limit := sort.Search(MaxLeaseFilesSize, tooLarge) - 1
	for name, file := range files {
		if len(file) > limit && !slices.Contains(whole, name) {
			files[name] = bytes.Clone(file[len(file)-limit:])
		}
	}
	return true
}

// ValidateLeaseFiles checks the names and encoded size of a lease's input files.
func ValidateLeaseFiles(files map[string][]byte) error {
	for name := range files {
		if err := pathname.ValidateFile(name); err != nil {
			return fmt.Errorf("invalid lease file name %q: %w", name, err)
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
