package issue

// Ingestion checkpoints the match before publishing comments or applying
// labels. Matched is -1 until decided, 0 for distinct, or the duplicate's
// issue number.
type Ingestion struct {
	Asked   *Display `json:"asked,omitempty"`
	Matched int      `json:"matched"`
	Done    bool     `json:"done,omitempty"`
}
