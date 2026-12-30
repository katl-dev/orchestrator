package ledger

type Followup struct {
	Key    string `json:"key"`    // a slug that stays the same when the Investigator runs again
	Kind   string `json:"kind"`   // task, design or spike
	Title  string `json:"title"`  // one line, at most 120 characters
	Body   string `json:"body"`   // at most 4,000 characters, containing the required line
	Blocks []int  `json:"blocks"` // dependants of the spike that must wait for it
	After  []int  `json:"after"`  // one-based positions of earlier follow-ups that must land first
}
