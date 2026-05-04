package demod

import "testing"

func TestICAOCacheAddAndContains(t *testing.T) {
	t.Parallel()

	cache := newICAOCache(4)

	cache.add(0xabcdef)
	cache.add(0x123456)

	if !cache.contains(0xabcdef) || !cache.contains(0x123456) {
		t.Errorf("recently-added entries missing from cache (size=%d)", cache.len())
	}

	if cache.contains(0x000001) {
		t.Error("never-added ICAO reports as present")
	}

	if cache.len() != 2 {
		t.Errorf("len = %d, want 2", cache.len())
	}
}

func TestICAOCacheDedupsRepeatedAdds(t *testing.T) {
	t.Parallel()

	cache := newICAOCache(4)

	cache.add(0xaaaaaa)
	cache.add(0xaaaaaa)
	cache.add(0xaaaaaa)

	if cache.len() != 1 {
		t.Errorf("len = %d after 3 dedupe adds, want 1", cache.len())
	}
}

func TestICAOCacheEvictsOldestWhenFull(t *testing.T) {
	t.Parallel()

	cache := newICAOCache(3)

	cache.add(0x000001)
	cache.add(0x000002)
	cache.add(0x000003)

	// At capacity. Adding a fourth should evict 0x000001.
	cache.add(0x000004)

	if cache.contains(0x000001) {
		t.Error("oldest entry was not evicted")
	}

	for _, kept := range []uint32{0x000002, 0x000003, 0x000004} {
		if !cache.contains(kept) {
			t.Errorf("entry %#x evicted unexpectedly", kept)
		}
	}

	if cache.len() != 3 {
		t.Errorf("len = %d, want 3 (still capped)", cache.len())
	}
}

func TestICAOCacheEvictAfterManyAdds(t *testing.T) {
	t.Parallel()

	// Verify steady-state: pushing capacity*N entries through a
	// cache of `capacity` size keeps len bounded and the most
	// recently-added entries present.
	cache := newICAOCache(8)

	for i := range uint32(100) {
		cache.add(i)
	}

	if cache.len() != 8 {
		t.Errorf("len = %d after 100 adds to cap-8 cache, want 8", cache.len())
	}

	for i := uint32(92); i < 100; i++ {
		if !cache.contains(i) {
			t.Errorf("most-recent entry %#x missing", i)
		}
	}

	for i := range uint32(92) {
		if cache.contains(i) {
			t.Errorf("old entry %#x not evicted", i)
		}
	}
}
