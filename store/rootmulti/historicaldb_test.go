package rootmulti

import (
	"bytes"
	stderrors "errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/crypto-org-chain/cronos-store/memiavl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	log "cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// TestHistoricalDBCacheReuse verifies that repeated queries to the same
// historical version result in only one memiavl.Load call.
func TestHistoricalDBCacheReuse(t *testing.T) {
	numVersions := 3
	store, versions := newTestStore(t, numVersions)
	defer store.Close()

	// Query an earlier version (not the current one).
	targetVersion := versions[0]

	cache := store.historicalDBCache
	require.NotNil(t, cache)

	var loadCount int32
	loadFn := func() (*memiavl.DB, error) {
		atomic.AddInt32(&loadCount, 1)
		opts := store.opts
		opts.TargetVersion = uint32(targetVersion)
		opts.ReadOnly = true
		return memiavl.Load(store.dir, opts, store.chainId)
	}

	// Borrow the entry multiple times.
	const borrowTimes = 5
	entries := make([]*pinnedDB, borrowTimes)
	for i := 0; i < borrowTimes; i++ {
		entry, err := cache.borrow(targetVersion, pinLoad(loadFn))
		require.NoError(t, err)
		entries[i] = entry
	}

	// All borrows should return the same entry with refs accumulated.
	for i := 1; i < borrowTimes; i++ {
		require.Equal(t, entries[0], entries[i], "all borrows should return same entry")
	}

	// Load should have been called only once (subsequent borrows hit the cache).
	require.Equal(t, int32(1), atomic.LoadInt32(&loadCount), "memiavl.Load should be called only once")

	// Release all borrows.
	for _, e := range entries {
		require.NoError(t, e.release())
	}

	// Entry should still be in the cache, held only by the cache.
	cache.mu.Lock()
	found := false
	for _, e := range cache.entries {
		if e.version == targetVersion {
			found = true
			require.EqualValues(t, 1, e.db.refs.Load(), "only the cache holds it")
		}
	}
	cache.mu.Unlock()
	require.True(t, found, "entry should still be in cache after all releases")
}

// TestHistoricalDBCacheEviction verifies that when more than maxSize distinct
// versions are queried, the oldest entry is evicted from the cache.
func TestHistoricalDBCacheEviction(t *testing.T) {
	maxSize := 2
	numVersions := maxSize + 2 // need more versions than the cache can hold
	store, versions := newTestStore(t, numVersions)
	defer store.Close()

	// Use a small cache so eviction happens quickly.
	smallCache := newHistoricalDBCache(maxSize)

	// Track the entries we borrow.
	entries := make([]*pinnedDB, numVersions)
	for i, v := range versions {
		entry, err := smallCache.borrow(v, pinLoad(func() (*memiavl.DB, error) {
			opts := store.opts
			opts.TargetVersion = uint32(v)
			opts.ReadOnly = true
			return memiavl.Load(store.dir, opts, store.chainId)
		}))
		require.NoError(t, err)
		entries[i] = entry
		// Release immediately so refs drop to 0.
		require.NoError(t, entry.release())
	}

	// After loading numVersions entries into a cache of maxSize, only the most
	// recently used maxSize entries should remain.
	smallCache.mu.Lock()
	cacheLen := len(smallCache.entries)
	cachedVersions := make(map[int64]bool)
	for _, e := range smallCache.entries {
		cachedVersions[e.version] = true
	}
	smallCache.mu.Unlock()

	require.Equal(t, maxSize, cacheLen, "cache should hold exactly maxSize entries")

	// The oldest entries (versions[0] and versions[1]) should have been evicted.
	for i := 0; i < numVersions-maxSize; i++ {
		require.False(t, cachedVersions[versions[i]], "oldest versions should be evicted")
	}
	// The newest entries should remain.
	for i := numVersions - maxSize; i < numVersions; i++ {
		require.True(t, cachedVersions[versions[i]], "newest versions should be cached")
	}

	// Close the small cache (not the store's).
	require.NoError(t, smallCache.close())
}

// TestHistoricalDBCacheConcurrent verifies that the cache is goroutine-safe
// when multiple goroutines query different historical versions simultaneously.
func TestHistoricalDBCacheConcurrent(t *testing.T) {
	numVersions := 6
	store, versions := newTestStore(t, numVersions)
	defer store.Close()

	cache := newHistoricalDBCache(3) // smaller than numVersions to force evictions

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		borrowed = make(map[*pinnedDB]struct{})
	)
	const goroutines = 10

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v := versions[i%numVersions]
			entry, err := cache.borrow(v, pinLoad(func() (*memiavl.DB, error) {
				opts := store.opts
				opts.TargetVersion = uint32(v)
				opts.ReadOnly = true
				return memiavl.Load(store.dir, opts, store.chainId)
			}))
			if !assert.NoError(t, err, "borrow version %d", v) {
				return
			}
			mu.Lock()
			borrowed[entry] = struct{}{}
			mu.Unlock()
			assert.NoError(t, entry.release())
		}(i)
	}

	wg.Wait()

	refs := cachedRefs(cache)
	require.LessOrEqual(t, len(refs), cache.maxSize)
	for v, n := range refs {
		require.Zero(t, n, "version %d is still borrowed", v)
	}
	require.NoError(t, cache.close())
	for db := range borrowed {
		require.Zero(t, db.refs.Load(), "every DB the cache handed out must be closed once it is drained")
	}
}

func TestHistoricalDBCacheServesButDoesNotCacheLoadRacingInvalidate(t *testing.T) {
	store, versions := newTestStore(t, 2)
	defer store.Close()

	cache := store.historicalDBCache
	targetVersion := versions[0]
	blockedLoad := func(unblock <-chan struct{}) func() (*memiavl.DB, error) {
		return func() (*memiavl.DB, error) {
			<-unblock
			return loadAtVersion(store.dir, store.opts, store.chainId, targetVersion)
		}
	}
	borrowAsync := func(load func() (*memiavl.DB, error)) <-chan *pinnedDB {
		ch := make(chan *pinnedDB, 1)
		go func() {
			e, err := cache.borrow(targetVersion, pinLoad(load))
			assert.NoError(t, err)
			ch <- e
		}()
		return ch
	}

	const staleBorrowers = 3
	unblockStale := make(chan struct{})
	staleLoad := blockedLoad(unblockStale)
	stale := make([]<-chan *pinnedDB, staleBorrowers)
	for i := range stale {
		stale[i] = borrowAsync(staleLoad)
	}
	require.Eventually(t, func() bool { return loadingCall(cache, targetVersion) != nil }, 10*time.Second, time.Millisecond)
	staleCall := loadingCall(cache, targetVersion)
	waitForWaiters(t, cache, staleCall, staleBorrowers-1)

	// a reload lands while the stale load is in flight.
	require.NoError(t, cache.invalidate())

	unblockFresh := make(chan struct{})
	fresh := []<-chan *pinnedDB{borrowAsync(blockedLoad(unblockFresh))}
	require.Eventually(t, func() bool { c := loadingCall(cache, targetVersion); return c != nil && c != staleCall }, 10*time.Second, time.Millisecond,
		"a borrower after invalidate joined the load over the old directory")
	freshCall := loadingCall(cache, targetVersion)

	close(unblockStale)
	var racing *pinnedDB
	for i, ch := range stale {
		e := <-ch
		if i == 0 {
			racing = e
		}
		require.Same(t, racing, e)
	}
	require.EqualValues(t, staleBorrowers, racing.refs.Load())
	require.Empty(t, cachedRefs(cache))
	require.Same(t, freshCall, loadingCall(cache, targetVersion), "the stale load must not drop the fresh one")

	fresh = append(fresh, borrowAsync(blockedLoad(unblockFresh)))
	waitForWaiters(t, cache, freshCall, 1)
	close(unblockFresh)
	freshEntry := <-fresh[0]
	require.Same(t, freshEntry, <-fresh[1])
	require.NotSame(t, freshEntry, racing)
	require.Equal(t, map[int64]int{targetVersion: 2}, cachedRefs(cache), "only the fresh load is cached")

	for range staleBorrowers - 1 {
		require.NoError(t, racing.release())
		require.NotEmpty(t, racing.db.Trees(), "the uncached DB must stay open while borrowed")
	}
	require.NoError(t, racing.release())
	require.Empty(t, racing.db.Trees(), "the uncached DB must be closed on its last release")
	require.NoError(t, freshEntry.release())
	require.NoError(t, freshEntry.release())
	require.Empty(t, cache.loadSem)
}

func cachedVersions(c *historicalDBCache) []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	versions := make([]int64, 0, len(c.entries))
	for _, e := range c.entries {
		versions = append(versions, e.version)
	}
	return versions
}

func cachedRefs(c *historicalDBCache) map[int64]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	refs := make(map[int64]int, len(c.entries))
	for _, e := range c.entries {
		refs[e.version] = int(e.db.refs.Load()) - 1 // exclude the cache's own reference
	}
	return refs
}

func loadingCall(c *historicalDBCache, version int64) *historicalDBLoad {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loading[version]
}

func waitForWaiters(t *testing.T, c *historicalDBCache, call *historicalDBLoad, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return call.waiters == n
	}, 10*time.Second, time.Millisecond, "borrowers never joined the load")
}

// Concurrent misses for one version must share a single load and see its
// outcome, and a failed load must not stick: the next borrow loads again.
func TestHistoricalDBCacheSingleflight(t *testing.T) {
	store, versions := newTestStore(t, 2)
	t.Cleanup(func() { store.Close() })
	version := versions[0]
	loadOK := func() (*memiavl.DB, error) {
		return loadAtVersion(store.dir, store.opts, store.chainId, version)
	}
	errLoad := stderrors.New("load failed")
	const borrowers = 8

	testCases := []struct {
		name       string
		load       func() (*memiavl.DB, error)
		midLoad    func(c *historicalDBCache)
		wantErr    error
		wantFailed int
	}{
		{"load succeeds", loadOK, nil, nil, 0},
		{"load fails", func() (*memiavl.DB, error) { return nil, errLoad }, nil, errLoad, borrowers},
		// the panicking loader itself returns nothing.
		{"load panics", func() (*memiavl.DB, error) { panic("boom") }, nil, errHistoricalDBLoadAborted, borrowers - 1},
		{"cache closed mid-load", loadOK, func(c *historicalDBCache) { require.NoError(t, c.close()) }, errHistoricalDBCacheClosed, borrowers},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newHistoricalDBCache(2)
			t.Cleanup(func() { require.NoError(t, cache.close()) })

			var loads atomic.Int32
			var loaded *memiavl.DB
			unblock := make(chan struct{})
			load := func() (*memiavl.DB, error) {
				loads.Add(1)
				<-unblock
				db, err := tc.load()
				loaded = db
				return db, err
			}

			entries := make([]*pinnedDB, borrowers)
			errs := make([]error, borrowers)
			var wg sync.WaitGroup
			for i := range borrowers {
				wg.Go(func() {
					defer func() { _ = recover() }() // the loader re-panics in the panic case
					entries[i], errs[i] = cache.borrow(version, pinLoad(load))
				})
			}

			require.Eventually(t, func() bool { return loadingCall(cache, version) != nil }, 10*time.Second, time.Millisecond)
			waitForWaiters(t, cache, loadingCall(cache, version), borrowers-1)
			if tc.midLoad != nil {
				tc.midLoad(cache)
			}
			close(unblock)
			wg.Wait()

			require.Equal(t, int32(1), loads.Load())
			require.Empty(t, cache.loadSem)
			var failed int
			for i := range borrowers {
				if tc.wantErr == nil {
					require.NoError(t, errs[i])
					require.Same(t, entries[0], entries[i])
					require.NoError(t, entries[i].release())
				} else if errs[i] != nil {
					require.ErrorIs(t, errs[i], tc.wantErr)
					failed++
				}
			}
			if tc.wantErr == nil {
				require.Equal(t, map[int64]int{version: 0}, cachedRefs(cache))
				return
			}
			require.Equal(t, tc.wantFailed, failed)
			if loaded != nil {
				require.Empty(t, loaded.Trees(), "a DB no borrower got must be closed")
			}
			if tc.midLoad != nil {
				return
			}

			entry, err := cache.borrow(version, pinLoad(loadOK))
			require.NoError(t, err)
			require.NoError(t, entry.release())
		})
	}
}

func TestHistoricalDBCacheEvictBelow(t *testing.T) {
	store, versions := newTestStore(t, 3)
	t.Cleanup(func() { store.Close() })

	testCases := []struct {
		name     string
		borrowed bool
	}{
		{"unborrowed entry closes on eviction", false},
		{"borrowed entry closes on its last release", true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newHistoricalDBCache(len(versions))
			t.Cleanup(func() { require.NoError(t, cache.close()) })
			entries := make([]*pinnedDB, len(versions))
			for i, v := range versions {
				e, err := cache.borrow(v, pinLoad(func() (*memiavl.DB, error) {
					return loadAtVersion(store.dir, store.opts, store.chainId, v)
				}))
				require.NoError(t, err)
				entries[i] = e
			}
			for _, e := range entries[1:] {
				require.NoError(t, e.release())
			}
			pruned := entries[0]
			if !tc.borrowed {
				require.NoError(t, pruned.release())
			}

			require.NoError(t, cache.evictBelow(versions[1]))

			require.Equal(t, []int64{versions[2], versions[1]}, cachedVersions(cache), "retained entries keep their LRU order")
			if tc.borrowed {
				require.NotEmpty(t, pruned.db.Trees(), "a borrowed entry must stay open")
				require.NoError(t, pruned.release())
			}
			require.Empty(t, pruned.db.Trees(), "the pruned entry must be closed")
		})
	}
}

func TestHistoricalReadEvictsPrunedCachedDB(t *testing.T) {
	query := func(rs *Store, height int64) error {
		_, err := rs.Query(&types.RequestQuery{Path: "/" + testStoreName + "/key", Data: []byte("k"), Height: height})
		return err
	}
	testCases := []struct {
		name    string
		read    func(rs *Store, pruned int64) error
		wantErr error
	}{
		{"query pruned height", query, sdkerrors.ErrInvalidHeight},
		{"cache multistore pruned height", func(rs *Store, pruned int64) error {
			_, err := rs.CacheMultiStoreWithVersion(pruned)
			return err
		}, sdkerrors.ErrInvalidHeight},
		{"query retained height", func(rs *Store, _ int64) error { return query(rs, rs.EarliestVersion()) }, nil},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rs, key := newLoadedStore(t, memiavl.Options{SnapshotInterval: 1, SnapshotKeepRecent: 1})
			for i := 0; i < 3; i++ {
				rs.GetKVStore(key).Set([]byte("k"), []byte{byte(i)})
				rs.Commit()
			}
			pruned := rs.EarliestVersion()
			require.Less(t, pruned, rs.LatestVersion())
			require.NoError(t, query(rs, pruned))
			require.Contains(t, cachedRefs(rs.historicalDBCache), pruned)

			require.Eventually(t, func() bool {
				rs.Commit()
				return rs.EarliestVersion() > pruned && rs.EarliestVersion() < rs.LatestVersion()
			}, 10*time.Second, time.Millisecond, "the cached height must be pruned")

			err := tc.read(rs, pruned)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.NotContains(t, cachedRefs(rs.historicalDBCache), pruned, "a pruned height's DB keeps its deleted snapshot mapped")
		})
	}
}

func TestLoadAtVersionDisablesZeroCopy(t *testing.T) {
	dir := t.TempDir()
	db, err := memiavl.Load(dir, memiavl.Options{
		CreateIfMissing:   true,
		InitialStores:     []string{testStoreName},
		AsyncCommitBuffer: -1,
	}, TestAppChainID)
	require.NoError(t, err)
	require.NoError(t, db.ApplyChangeSet(testStoreName, memiavl.ChangeSet{Pairs: []*memiavl.KVPair{{Key: []byte("k"), Value: bytes.Repeat([]byte("v"), 64)}}}))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.WaitAsyncCommit())
	// force a real on-disk snapshot so loadAtVersion loads an mmap-backed PersistedNode tree, not a WAL-replayed one
	require.NoError(t, db.RewriteSnapshot())
	require.NoError(t, db.Close())

	// CacheSize: 0 forces every Get through the real path instead of a cache hit
	opts := memiavl.Options{ZeroCopy: true, CacheSize: 0}
	historical, err := loadAtVersion(dir, opts, TestAppChainID, 1)
	require.NoError(t, err)
	defer historical.Close()

	tree := historical.TreeByName(testStoreName)
	require.NotNil(t, tree)

	want := bytes.Repeat([]byte("v"), 64)
	first := tree.Get([]byte("k"))
	second := tree.Get([]byte("k"))
	require.Equal(t, want, first)
	// compare backing addresses, not require.NotEqual (which follows pointers and would treat equal content as equal)
	firstAddr := uintptr(unsafe.Pointer(unsafe.SliceData(first)))
	secondAddr := uintptr(unsafe.Pointer(unsafe.SliceData(second)))
	require.NotEqual(t, firstAddr, secondAddr,
		"loadAtVersion must force ZeroCopy off so historical reads are cloned, not aliased to the mmap")
}

func TestHistoricalQueryResultSurvivesCacheEviction(t *testing.T) {
	numVersions := defaultHistoricalDBCacheSize + 1
	dir := t.TempDir()
	store := NewStore(dir, log.NewNopLogger(), false, false, TestAppChainID)
	store.SetMemIAVLOptions(memiavl.Options{
		// larger than numVersions so the background rewrite never fires; snapshots are written synchronously below instead
		SnapshotInterval:   uint32(numVersions + 10),
		SnapshotKeepRecent: uint32(numVersions + 1),
		ZeroCopy:           true, // simulates operator's memiavl.zero-copy=true
		CacheSize:          0,
	})

	key := types.NewKVStoreKey(testStoreName)
	store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	require.NoError(t, store.LoadLatestVersion())
	t.Cleanup(func() { store.Close() })

	values := make([][]byte, numVersions)
	versions := make([]int64, numVersions)
	for i := 0; i < numVersions; i++ {
		values[i] = []byte(fmt.Sprintf("value-%d", i))
		kvStore := store.GetKVStore(key)
		kvStore.Set([]byte("k"), values[i])
		cid := store.Commit()
		versions[i] = cid.Version
		require.NoError(t, store.db.WaitAsyncCommit())
		require.NoError(t, store.db.RewriteSnapshot())
	}
	// one more commit so no queried version is current, else Query would read the latest-height snapshot instead of historicalDBCache
	finalCid := store.Commit()
	require.Greater(t, finalCid.Version, versions[numVersions-1])
	require.NoError(t, store.db.WaitAsyncCommit())

	path := "/" + testStoreName + "/key"

	// this entry gets evicted once defaultHistoricalDBCacheSize more distinct versions are queried after it
	res0, err := store.Query(&types.RequestQuery{Path: path, Data: []byte("k"), Height: versions[0], Prove: true})
	require.NoError(t, err)
	require.Equal(t, values[0], res0.Value)
	require.NotNil(t, res0.ProofOps)
	require.NotEmpty(t, res0.ProofOps.Ops)

	// the last of these evicts version[0]'s unborrowed entry, closing it synchronously
	for i := 1; i <= defaultHistoricalDBCacheSize; i++ {
		_, err := store.Query(&types.RequestQuery{Path: path, Data: []byte("k"), Height: versions[i], Prove: true})
		require.NoError(t, err)
	}

	store.historicalDBCache.mu.Lock()
	evicted := true
	for _, e := range store.historicalDBCache.entries {
		if e.version == versions[0] {
			evicted = false
		}
	}
	store.historicalDBCache.mu.Unlock()
	require.True(t, evicted, "version[0]'s entry should have been evicted")

	// a result still aliasing the unmapped snapshot faults; make that a failing panic instead of killing the test binary
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	require.Equal(t, values[0], res0.Value)
	require.NotEmpty(t, res0.ProofOps.Ops)
}

func pinLoad(load func() (*memiavl.DB, error)) func() (*pinnedDB, error) {
	return func() (*pinnedDB, error) {
		db, err := load()
		if err != nil {
			return nil, err
		}
		return newPinnedDB(db, nil), nil
	}
}
