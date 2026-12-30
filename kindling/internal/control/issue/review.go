package issue

func (r Review) MatchesRequirement(l Ledger) bool {
	_, revision := l.RequirementDirection()
	return r.RequirementRevision.Equal(revision)
}

const CheckerFailedDetail = "checker failed"

const (
	SeverityBlocking = "blocking"
	SeverityNit      = "nit"
	SeverityFollowUp = "follow-up"

	// The grounds Kindling records for blocking findings.
	GroundDoneWhen   = "done_when"
	GroundRegression = "regression"
	GroundRule       = "rule"
)

// A missing DraftEvidence in a stored review means the filing text was
// rendered without a record of whether it retained the verified finding.
type ReviewDraftEvidence struct {
	Members      int        `json:"members"`
	CoveredSites []Location `json:"covered_sites,omitempty"` // sites of duplicate findings represented by the draft
	Exclusion    string     `json:"exclusion,omitempty"`
}

func (f Finding) FilesFollowUp() bool {
	return f.Severity == SeverityFollowUp && f.Draft != nil
}
