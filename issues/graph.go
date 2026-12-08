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

// ClosesCycle reports whether recording that blocker blocks waiting would
// close a cycle, a self-link included.
func ClosesCycle[K comparable](waiting, blocker K, blockers func(K) ([]K, error)) (bool, error) {
	return Reaches(blocker, waiting, blockers)
}

// InCycles returns, in the order of keys and each once, the keys that lie on a
// cycle of the graph blockers describes. A key is on a cycle when one of its
// blockers reaches it. Keys reached only through blockers are walked but not
// reported. The walk makes O(V·(V+E)) calls to blockers in the worst case.
func InCycles[K comparable](keys []K, blockers func(K) ([]K, error)) ([]K, error) {
	seen := make(map[K]bool, len(keys))
	var cyclic []K
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true

		direct, err := blockers(key)
		if err != nil {
			return nil, err
		}
		for _, blocker := range direct {
			closes, err := ClosesCycle(key, blocker, blockers)
			if err != nil {
				return nil, err
			}
			if closes {
				cyclic = append(cyclic, key)
				break
			}
		}
	}
	return cyclic, nil
}
