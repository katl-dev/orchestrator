package issue

type ClosureResult struct {
	Verdict      string                   `json:"verdict"`
	Reason       string                   `json:"reason"`
	Account      []RequirementDisposition `json:"account"`
	Replacements []ClosureReplacement     `json:"replacements"`
	Drafts       DraftSet                 `json:"drafts"`
}

type RequirementDisposition struct {
	Quote       string `json:"quote"`
	Disposition string `json:"disposition,omitempty"`
	Evidence    string `json:"evidence"`
	Issue       int    `json:"issue"`
	Draft       string `json:"draft"`
}

type ClosureReplacement struct {
	Issue    int    `json:"issue"`
	Revision string `json:"revision"`
	Body     string `json:"body"`
}
