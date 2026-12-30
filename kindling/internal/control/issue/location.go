package issue

import (
	"fmt"
	"strings"
)

// Located names a location as its path and line.
func Located(at Location) string {
	return fmt.Sprintf("%s:%d", at.Path, at.Line)
}

// Locations names each location, separated by commas.
func Locations(at []Location) string {
	labels := make([]string, 0, len(at))
	for _, place := range at {
		labels = append(labels, Located(place))
	}
	return strings.Join(labels, ", ")
}
