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

// Next returns the ranking of a new resync. An issue seen started stays
// started, since the ledger that showed it is absent from the resync.
func (r *Ranking) Next(keys map[int]Key) *Ranking {
	for n, k := range keys {
		if r.Of(n).Started {
			k.Started = true
			keys[n] = k
		}
	}
	return &Ranking{keys: keys}
}

// MarkStarted ranks issue n as started. The caller must exclude a concurrent
// replacement of the ranking by Next, which would lose the mark.
func (r *Ranking) MarkStarted(n int) {
	k := r.Of(n)
	k.Started = true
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
