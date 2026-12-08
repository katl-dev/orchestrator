package agent

// Tokens counts the tokens of one model by the kinds that are priced apart.
// Every cache-write token is in exactly one of the three write counts.
type Tokens struct {
	Input           int64
	Output          int64
	CacheRead       int64
	CacheWriteShort int64 // written at the provider's standard retention
	CacheWriteLong  int64 // written at an extended retention
	// CacheWriteUnstated counts writes whose retention was not reported.
	CacheWriteUnstated int64
}

// Add sums disjoint token counts by kind.
func (t Tokens) Add(other Tokens) Tokens {
	return Tokens{
		Input:              t.Input + other.Input,
		Output:             t.Output + other.Output,
		CacheRead:          t.CacheRead + other.CacheRead,
		CacheWriteShort:    t.CacheWriteShort + other.CacheWriteShort,
		CacheWriteLong:     t.CacheWriteLong + other.CacheWriteLong,
		CacheWriteUnstated: t.CacheWriteUnstated + other.CacheWriteUnstated,
	}
}

// TotalWrites returns the cache-write count across all retentions.
func (t Tokens) TotalWrites() int64 {
	return t.CacheWriteShort + t.CacheWriteLong + t.CacheWriteUnstated
}

// Cost is the list price of t in dollars. Writes of unstated retention are
// priced at the higher write rate, so the result is then an upper bound.
func (p Price) Cost(t Tokens) float64 {
	return (float64(t.Input)*p.Input +
		float64(t.Output)*p.Output +
		float64(t.CacheRead)*p.CacheRead +
		float64(t.CacheWriteShort)*p.CacheWrite +
		float64(t.CacheWriteLong)*p.CacheWriteLong +
		float64(t.CacheWriteUnstated)*max(p.CacheWrite, p.CacheWriteLong)) / 1e6
}
