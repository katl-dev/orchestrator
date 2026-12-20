package roles

import "math"

// JourneySpec is the shared planner and implementer journey result group.
// Decode it from a validated result, using NodeCount for the lease's node count.
type JourneySpec struct {
	Goal   string   `json:"goal"`
	Nodes  string   `json:"nodes"`
	Config string   `json:"config"`
	Before *string  `json:"before"`
	Steps  []string `json:"steps"`
	Expect []string `json:"expect"`
	Try    []string `json:"try"`
	Mode   string   `json:"mode"`
}

// NodeCount converts the decimal Line to the positive int32 range of a lease.
// The role validator uses this same conversion.
func (j JourneySpec) NodeCount() (int32, bool) {
	number, ok := citedNumber(j.Nodes)
	if !ok || number > math.MaxInt32 {
		return 0, false
	}
	return int32(number), true
}
