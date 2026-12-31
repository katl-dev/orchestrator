package roles

// SpreadMeasure identifies the evidence rule for a measured signal.
type SpreadMeasure string

const (
	MaxSpreadCandidates                 = 5
	SpreadWide            SpreadMeasure = "wide"
	SpreadHot             SpreadMeasure = "hot"
	SpreadTogether        SpreadMeasure = "together"
	SpreadTestMaintenance SpreadMeasure = "test_maintenance"
	SpreadUnitShare       SpreadMeasure = "unit_share"
	SpreadUnitGrowth      SpreadMeasure = "unit_growth"
	SpreadSeparateGroups  SpreadMeasure = "separate_groups"
	SpreadCoupledUnits    SpreadMeasure = "coupled_units"
	SpreadGainSet         SpreadMeasure = "gain_set"
	SpreadFirstSide                     = "first"
	SpreadSecondSide                    = "second"
)

// SpreadAnswer is one judgment over evidence supplied by code. Candidate and
// evidence identifiers are opaque Lines, so the same contract serves head and
// window reviews.
type SpreadAnswer struct {
	Candidates []SpreadCitation  `json:"candidates"`
	Decision   string            `json:"decision"`
	Reason     string            `json:"reason"`
	Obligation string            `json:"obligation"`
	NextEdit   string            `json:"next_edit"`
	Cost       string            `json:"cost"`
	CoveredBy  *int              `json:"covered_by"`
	Correction *SpreadCorrection `json:"correction"`
}

type SpreadCitation struct {
	Candidate string   `json:"candidate"`
	Evidence  []string `json:"evidence"`
}

// SpreadEvidenceSite is the trusted context for a window path citation.
// Path is the spelling at Commit. File is its identity at the window end.
type SpreadEvidenceSite struct {
	Commit string
	Path   string
	File   string
	Side   string
}

type SpreadCorrection struct {
	Title          string `json:"title"`
	Kind           string `json:"kind"`
	Change         string `json:"change"`
	Acceptance     string `json:"acceptance"`
	Planning       string `json:"planning"`
	PlanningReason string `json:"planning_reason"`
}

const spreadNonblank = "Must contain non-whitespace text."

// SpreadAnswersSchema is the shared structured-output property for judgments.
var SpreadAnswersSchema = `{
 "type":"array","items":{
 "type":"object","additionalProperties":false,
 "required":["candidates","decision","reason","obligation","next_edit","cost","covered_by","correction"],
 "properties":{
 "candidates":{"type":"array","items":{"type":"object","additionalProperties":false,
 "required":["candidate","evidence"],"properties":{"candidate":{"type":"string"},"evidence":{"type":"array","items":{"type":"string"}}}}},
 "decision":{"type":"string","enum":["leave","issue"]},
 "reason":{"type":"string","description":` + spreadTextDescription(lineType, spreadNonblank) + `},
 "obligation":{"type":"string","description":` + spreadTextDescription(lineType, spreadNonblank) + `},
 "next_edit":{"type":"string","description":` + spreadTextDescription(proseType, spreadNonblank) + `},
 "cost":{"type":"string","description":` + spreadTextDescription(proseType, spreadNonblank) + `},
 "covered_by":{"type":["integer","null"]},
 "correction":{"anyOf":[{"type":"null"},{"type":"object","additionalProperties":false,
 "required":["title","kind","change","acceptance","planning","planning_reason"],
 "properties":{
 "title":{"type":"string","description":` +
	spreadTextDescription(lineType, spreadNonblank+" The limit also holds after code neutralises mentions and issue references, which can add characters.") + `},
 "kind":{"type":"string","enum":["task","design"]},
 "change":{"type":"string","description":` + spreadTextDescription(proseType, spreadNonblank) + `},
 "acceptance":{"type":"string","description":` + spreadTextDescription(proseType, spreadNonblank) + `},
 "planning":{"type":"string","enum":["","plan","direct"]},
 "planning_reason":{"type":"string","description":` +
	spreadTextDescription(lineType, "For planning direct, must contain non-whitespace text. Otherwise an empty string.") + `}}}]}
 }}}`

func spreadTextDescription(typ, doc string) string {
	return string(schemaJSON(Entry{Type: typ, Doc: doc}.description()))
}
