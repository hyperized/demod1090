package demod

// ICAO cache
// ==========
//
// To recover a single-bit error in a DF 17/18 frame whose error
// landed inside the AA (announced-address) field, the demod needs
// a list of "trusted" ICAOs to try as the expected CRC residual.
// We populate that list from clean frames the demod has already
// validated: for any DF 17 / DF 18 frame whose CRC residual
// matches the AA extracted from the frame body, we add that AA
// (= ICAO) to a bounded cache.
//
// The cache is intentionally simple for v1:
//
//   - fixed capacity (icaoCacheCapacity)
//   - FIFO eviction (oldest insertion drops first)
//   - no TTL (eviction-by-capacity bounds memory and the natural
//     traffic mix keeps active aircraft warm; idle aircraft age
//     out as new ones arrive)
//   - dedup on add (re-adding an existing entry is a no-op; we do
//     not promote it to MRU, so the cache is approximate-LRU)
//
// Membership is checked O(1) via a uint32-keyed map; the entries
// slice keeps insertion order for eviction. Both structures are
// kept in sync inside the methods. Demodulator owns one cache;
// it is not safe for concurrent use, matching the Demodulator's
// single-producer contract.

// icaoCacheCapacity caps the cache size. 1024 ICAOs is enough to
// hold every aircraft within line-of-sight at a busy site (large
// airports rarely exceed ~250 simultaneous tracks); the false-
// positive rate from accidental cache hits scales linearly with
// capacity, so we don't want this much larger than necessary.
const icaoCacheCapacity = 1024

// icaoCache is a bounded set of recently-seen ICAO addresses.
// Use newICAOCache to construct one with the default capacity.
type icaoCache struct {
	capacity int
	entries  []uint32
	set      map[uint32]struct{}
}

func newICAOCache(capacity int) *icaoCache {
	return &icaoCache{
		capacity: capacity,
		entries:  make([]uint32, 0, capacity),
		set:      make(map[uint32]struct{}, capacity),
	}
}

// add records an ICAO. If the cache is at capacity the oldest
// entry is evicted; if the ICAO is already present the call is a
// no-op (we don't promote to MRU — the cache only needs to
// approximate "recently seen").
func (c *icaoCache) add(icao uint32) {
	if _, exists := c.set[icao]; exists {
		return
	}

	if len(c.entries) >= c.capacity {
		evicted := c.entries[0]
		c.entries = c.entries[1:]

		delete(c.set, evicted)
	}

	c.entries = append(c.entries, icao)
	c.set[icao] = struct{}{}
}

// contains reports whether icao is in the cache.
func (c *icaoCache) contains(icao uint32) bool {
	_, ok := c.set[icao]

	return ok
}

// len reports the current entry count. Useful for tests and for
// future telemetry.
func (c *icaoCache) len() int {
	return len(c.entries)
}
