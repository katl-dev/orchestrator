package control

import (
	"sync"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
)

// ranking is the order issues take slots in. The scheduler reads it while
// Kindling.mu may be held, so it has a lock of its own, under which it calls
// nothing. The zero value and nil rank by number alone.
type ranking struct {
	mu   sync.Mutex
	keys map[int]backlog.Key
}

func (r *ranking) of(n int) backlog.Key {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if k, ok := r.keys[n]; ok {
			return k
		}
	}
	return backlog.Key{Number: n}
}

// Before reports whether issue a ranks ahead of issue b.
func (r *ranking) Before(a, b int) bool { return r.of(a).Before(r.of(b)) }

// Urgent reports whether issue n is effectively p0.
func (r *ranking) Urgent(n int) bool { return r.of(n).Priority == backlog.P0 }

// next returns the ranking of a new resync. An issue seen started stays
// started, since the ledger that showed it is absent from the resync.
func (r *ranking) next(keys map[int]backlog.Key) *ranking {
	for n, k := range keys {
		if r.of(n).Started {
			k.Started = true
			keys[n] = k
		}
	}
	return &ranking{keys: keys}
}

func (r *ranking) markStarted(n int) {
	k := r.of(n)
	k.Started = true
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keys == nil {
		r.keys = map[int]backlog.Key{}
	}
	r.keys[n] = k
}

// markStarted holds mu so that a resync that replaces the ranking keeps the mark.
func (s *Kindling) markStarted(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranks.markStarted(n)
}
