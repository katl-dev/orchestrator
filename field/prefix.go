package field

import "unicode/utf8"

// PrefixBytes truncates text at a UTF-8 boundary.
func PrefixBytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}
