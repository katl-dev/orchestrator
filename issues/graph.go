package issues

// Reaches reports whether target is from, or blocks it directly or through
// other issues, as blockers lists them. It reads each issue once, so a cycle
// that does not pass through target ends the walk.
//
// A link recording that from blocks target closes a cycle exactly when this is
// true.
func Reaches[K comparable](from, target K, blockers func(K) ([]K, error)) (bool, error) {
	seen := map[K]bool{from: true}
	for next := []K{from}; len(next) > 0; {
		k := next[len(next)-1]
		next = next[:len(next)-1]
		if k == target {
			return true, nil
		}
		found, err := blockers(k)
		if err != nil {
			return false, err
		}
		for _, b := range found {
			if !seen[b] {
				seen[b] = true
				next = append(next, b)
			}
		}
	}
	return false, nil
}
