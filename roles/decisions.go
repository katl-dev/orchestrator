package roles

// DecisionGroup names one choice repeated across the whole change.
// Decode it from a validated implementer result.
type DecisionGroup struct {
	Decision string         `json:"decision"`
	Sites    []DecisionSite `json:"sites"`
}

// DecisionSite cites an added line, including a replacement. The result
// validator checks its shape. Whether it survived delivery is checked separately.
type DecisionSite struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}
