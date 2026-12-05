// Package grafana carries the dashboard definitions in the build, so that what
// a cluster loads matches the gauges of the running build.
package grafana

import (
	_ "embed"
	"slices"
)

//go:embed measures.json
var measures []byte

// Measures returns the dashboard of the budget measures.
func Measures() []byte { return slices.Clone(measures) }
