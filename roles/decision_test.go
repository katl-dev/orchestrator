package roles

import "testing"

// Reject positions the Decision parser cannot match and unusable answer lines.
func TestDecisionAnswerValidation(t *testing.T) {
	template, err := Load(DecisionRole)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, answers string }{
		{"numeric position", `{"item":1,"answer":"stop","reason":"Missing evidence."}`},
		{"padded position", `{"item":"01","answer":"stop","reason":"Missing evidence."}`},
		{"repeated position", `{"item":"1","answer":"stop","reason":"Missing evidence."},{"item":"1","answer":"continue","reason":"Checks passed."}`},
		{"blank answer", `{"item":"1","answer":" ","reason":"Missing evidence."}`},
		{"line separator", `{"item":"1","answer":"stop","reason":"One\u2028Two"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := template.Validate([]byte(`{"answers":[`+tc.answers+`]}`), Context{}); err == nil {
				t.Fatal("invalid answers accepted")
			}
		})
	}
}
