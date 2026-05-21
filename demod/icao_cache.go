package demod

import (
	"sync"
	"sync/atomic"
)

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
// The cache is intentionally simple:
//
//   - fixed capacity (icaoCacheCapacity)
//   - FIFO eviction (oldest insertion drops first)
//   - no TTL (eviction-by-capacity bounds memory and the natural
//     traffic mix keeps active aircraft warm; idle aircraft age
//     out as new ones arrive)
//   - dedup on add (re-adding an existing entry is a no-op; we do
//     not promote it to MRU, so the cache is approximate-LRU)
//
// Concurrency: the cache uses a lock-free copy-on-write snapshot
// for reads. contains() loads an *icaoSnapshot via atomic.Pointer
// (single load, no CAS, no mutex), then does a wait-free map
// lookup. Writes (add()) take a mutex, build a fresh snapshot
// (copying entries + rebuilding the set map), and atomically
// replace the pointer.
//
// This matters because EC's per-frame cache walk hits contains()
// up to 112 times (one per bit position in a long frame); on a
// matched-r1 + EC pipeline at full traffic that's ~170M lookups
// in 90s of IQ across 4 workers. The previous sync.RWMutex
// version showed ~24 % of total Pi CPU spent in the read-lock
// atomic counter + cache-line bouncing across cores. The snapshot
// pattern eliminates the read-side atomic almost entirely (one
// pointer load per call), trading a copy-on-write per add() that
// runs at most once per unique aircraft seen.

// icaoCacheCapacity caps the cache size. 1024 ICAOs is enough to
// hold every aircraft within line-of-sight at a busy site (large
// airports rarely exceed ~250 simultaneous tracks); the false-
// positive rate from accidental cache hits scales linearly with
// capacity, so we don't want this much larger than necessary.
const icaoCacheCapacity = 1024

// icaoSnapshot is the immutable read-side view of the cache. New
// snapshots are built on every add(); contains() reads through the
// atomic pointer with no synchronisation.
type icaoSnapshot struct {
	entries []uint32            // FIFO order, kept for the eviction policy
	set     map[uint32]struct{} // wait-free membership lookup
}

// icaoCache is a bounded, thread-safe set of recently-seen ICAO
// addresses. Reads are lock-free (atomic snapshot load). Writes
// serialise on a sync.Mutex and build a fresh snapshot.
//
// Use newICAOCache to construct one with the default capacity.
type icaoCache struct {
	current  atomic.Pointer[icaoSnapshot]
	writeMu  sync.Mutex
	capacity int
}

func newICAOCache(capacity int) *icaoCache {
	cache := &icaoCache{capacity: capacity}
	cache.current.Store(&icaoSnapshot{
		entries: make([]uint32, 0, capacity),
		set:     make(map[uint32]struct{}, capacity),
	})

	return cache
}

// add records an ICAO. If the cache is at capacity the oldest
// entry is evicted; if the ICAO is already present the call is a
// no-op (we don't promote to MRU — the cache only needs to
// approximate "recently seen").
//
// Always allocates a fresh snapshot on success; the old snapshot
// is dropped (its readers in flight finish their lookups against
// it via the pointer they already loaded). This is the price of
// the wait-free read path.
func (c *icaoCache) add(icao uint32) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	cur := c.current.Load()
	if _, exists := cur.set[icao]; exists {
		return
	}

	newLen := len(cur.entries)

	var newEntries []uint32

	if newLen >= c.capacity {
		// Evict the oldest entry by copying from index 1 onward.
		newEntries = make([]uint32, 0, c.capacity)
		newEntries = append(newEntries, cur.entries[1:]...)
	} else {
		newEntries = make([]uint32, 0, c.capacity)
		newEntries = append(newEntries, cur.entries...)
	}

	newEntries = append(newEntries, icao)

	newSet := make(map[uint32]struct{}, len(newEntries))
	for _, entry := range newEntries {
		newSet[entry] = struct{}{}
	}

	c.current.Store(&icaoSnapshot{
		entries: newEntries,
		set:     newSet,
	})
}

// contains reports whether icao is in the cache. Wait-free: a
// single atomic pointer load plus a map lookup against the
// immutable snapshot at that pointer.
func (c *icaoCache) contains(icao uint32) bool {
	snap := c.current.Load()
	_, ok := snap.set[icao]

	return ok
}

// len reports the current entry count. Useful for tests and for
// future telemetry. Wait-free, same atomic load path as contains.
func (c *icaoCache) len() int {
	return len(c.current.Load().entries)
}
