package issues

// Duplicate returns the issue in corpus that text repeats, when one does. A
// strong match counts: an identical text, or a score of at least StrongFloor.
// When near holds for any strong match, the strongest of those is returned, so
// an issue under the same parent wins over a better-scoring stranger;
// otherwise the strongest strong match overall is.
//
// Deliberate duplication: Intake.Default also picks a strong open match.
// Duplicate is kindling's ask-no-model default and prefers a near match at the
// fixed floor. Join them if kindling's measures call for moving filing onto Intake.
func Duplicate(text Text, corpus map[int]Text, near func(number int) bool) (Match, bool) {
	var far *Match
	// -1 is no issue's number, so text is always the query.
	for _, m := range NewScorer(corpus).Rank(text, -1) {
		if !m.Strong() {
			continue
		}
		if near != nil && near(m.Number) {
			return m, true
		}
		if far == nil {
			far = &m
		}
	}
	if far == nil {
		return Match{}, false
	}
	return *far, true
}
