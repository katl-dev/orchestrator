package issue

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Located names a location as its path and line.
func Located(at ledger.Location) string {
	return fmt.Sprintf("%s:%d", at.Path, at.Line)
}

// Locations names each location, separated by commas.
func Locations(at []ledger.Location) string {
	labels := make([]string, 0, len(at))
	for _, place := range at {
		labels = append(labels, Located(place))
	}
	return strings.Join(labels, ", ")
}
