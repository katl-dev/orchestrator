package backlog

import "sync"

// Ranking is the order issues take slots in. A scheduler reads it while its
// caller may hold other locks, so it has a lock of its own, under which it
// calls nothing. The zero value and nil rank by number alone.
type Ranking struct {
	mu   sync.Mutex
	keys map[int]Key
}

// Of returns the key issue n ranks by.
func (r *Ranking) Of(n int) Key {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if k, ok := r.keys[n]; ok {
			return k
		}
	}
	return Key{Number: n}
}

// Before reports whether issue a ranks ahead of issue b.
func (r *Ranking) Before(a, b int) bool { return r.Of(a).Before(r.Of(b)) }

// Urgent reports whether issue n is effectively p0.
func (r *Ranking) Urgent(n int) bool { return r.Of(n).Priority == P0 }

// NewRanking takes ownership of the keys of a new resync.
func NewRanking(keys map[int]Key) *Ranking {
	return &Ranking{keys: keys}
}

// SetNeedsPlan changes just the planning key. The caller serializes writes
// with other updates and replacement of the ranking.
func (r *Ranking) SetNeedsPlan(n int, needsPlan bool) {
	k := r.Of(n)
	k.NeedsPlan = needsPlan
	r.Set(k)
}

// Set replaces the key of one issue.
func (r *Ranking) Set(k Key) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keys == nil {
		r.keys = map[int]Key{}
	}
	r.keys[k.Number] = k
}
