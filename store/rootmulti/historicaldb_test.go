package rootmulti

import (
	"bytes"
	stderrors "errors"
	"fmt"
	"runtime/debug"
	"slices"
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

	// Borrow the DB multiple times.
	const borrowTimes = 5
	dbs := make([]*pinnedDB, borrowTimes)
	for i := 0; i < borrowTimes; i++ {
		db, err := cache.borrow(targetVersion, pinLoad(loadFn))
		require.NoError(t, err)
		dbs[i] = db
	}

	for i := 1; i < borrowTimes; i++ {
		require.Same(t, dbs[0], dbs[i], "all borrows should return same DB")
	}

	// Load should have been called only once (subsequent borrows hit the cache).
	require.Equal(t, int32(1), atomic.LoadInt32(&loadCount), "memiavl.Load should be called only once")

	// Release all borrows.
	for _, e := range dbs {
		require.NoError(t, e.release())
	}

	require.Equal(t, map[int64]int{targetVersion: 0}, cachedRefs(cache), "entry should stay cached, unborrowed, after all releases")
}

// TestHistoricalDBCacheEviction verifies that when more than maxSize distinct
// versions are queried, the oldest entry is evicted from the cache.
func TestHistoricalDBCacheEviction(t *testing.T) {
	maxSize := 2
	numVersions := maxSize + 2 // need more versions than the cache can hold
	store, versions := newTestStore(t, numVersions)
	defer store.Close()

	// Use a small cache so eviction happens quickly.
	smallCache := newHistoricalDBCache(maxSize, log.NewNopLogger())

	// Track the DBs we borrow.
	dbs := make([]*pinnedDB, numVersions)
	for i, v := range versions {
		db, err := smallCache.borrow(v, pinLoad(func() (*memiavl.DB, error) {
			opts := store.opts
			opts.TargetVersion = uint32(v)
			opts.ReadOnly = true
			return memiavl.Load(store.dir, opts, store.chainId)
		}))
		require.NoError(t, err)
		dbs[i] = db
		// Release immediately so refs drop to 0.
		require.NoError(t, db.release())
	}

	// After loading numVersions entries into a cache of maxSize, only the most
	// recently used maxSize entries should remain.
	newestFirst := slices.Clone(versions[numVersions-maxSize:])
	slices.Reverse(newestFirst)
	require.Equal(t, newestFirst, cachedVersions(smallCache), "only the newest maxSize versions stay cached")
	for _, evicted := range dbs[:numVersions-maxSize] {
		require.Empty(t, evicted.db.Trees(), "an evicted unborrowed DB must be closed")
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

	cache := newHistoricalDBCache(3, log.NewNopLogger()) // smaller than numVersions to force evictions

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
			db, err := cache.borrow(v, pinLoad(func() (*memiavl.DB, error) {
				opts := store.opts
				opts.TargetVersion = uint32(v)
				opts.ReadOnly = true
				return memiavl.Load(store.dir, opts, store.chainId)
			}))
			if !assert.NoError(t, err, "borrow version %d", v) {
				return
			}
			mu.Lock()
			borrowed[db] = struct{}{}
			mu.Unlock()
			assert.NoError(t, db.release())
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
	loadOK := store.loaderAt(targetVersion)

	const staleBorrowers = 3
	unblockStale := make(chan struct{})
	stale, staleCall := borrowJoined(t, cache, targetVersion, staleBorrowers, gatedLoad(unblockStale, loadOK))

	// a reload lands while the stale load is in flight.
	require.NoError(t, cache.invalidate())

	unblockFresh := make(chan struct{})
	fresh := borrowAsync(cache, targetVersion, gatedLoad(unblockFresh, loadOK))
	require.Eventually(t, func() bool { c := loadingCall(cache, targetVersion); return c != nil && c != staleCall }, 10*time.Second, time.Millisecond,
		"a borrower after invalidate joined the load over the old directory")
	freshCall := loadingCall(cache, targetVersion)

	close(unblockStale)
	racing := (<-stale[0]).mustDB(t)
	for _, ch := range stale[1:] {
		require.Same(t, racing, (<-ch).mustDB(t))
	}
	require.EqualValues(t, staleBorrowers, racing.refs.Load())
	require.Empty(t, cachedRefs(cache))
	require.Same(t, freshCall, loadingCall(cache, targetVersion), "the stale load must not drop the fresh one")

	freshWaiter := borrowAsync(cache, targetVersion, gatedLoad(unblockFresh, loadOK))
	waitForWaiters(t, cache, freshCall, 1)
	close(unblockFresh)
	freshDB := (<-fresh).mustDB(t)
	require.Same(t, freshDB, (<-freshWaiter).mustDB(t))
	require.NotSame(t, freshDB, racing)
	require.Equal(t, map[int64]int{targetVersion: 2}, cachedRefs(cache), "only the fresh load is cached")

	for range staleBorrowers - 1 {
		require.NoError(t, racing.release())
		require.NotEmpty(t, racing.db.Trees(), "the uncached DB must stay open while borrowed")
	}
	require.NoError(t, racing.release())
	require.Empty(t, racing.db.Trees(), "the uncached DB must be closed on its last release")
	require.NoError(t, freshDB.release())
	require.NoError(t, freshDB.release())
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

func gatedLoad(unblock <-chan struct{}, load func() (*memiavl.DB, error)) func() (*memiavl.DB, error) {
	return func() (*memiavl.DB, error) {
		<-unblock
		return load()
	}
}

type borrowResult struct {
	db       *pinnedDB
	err      error
	panicVal any
}

func (r borrowResult) mustDB(t *testing.T) *pinnedDB {
	t.Helper()
	require.Nil(t, r.panicVal)
	require.NoError(t, r.err)
	return r.db
}

func borrowAsync(c *historicalDBCache, version int64, load func() (*memiavl.DB, error)) <-chan borrowResult {
	return borrowPinnedAsync(c, version, pinLoad(load))
}

// borrowPinnedAsync recovers a panic so a panicking loader fails only its own borrower's result.
func borrowPinnedAsync(c *historicalDBCache, version int64, load func() (*pinnedDB, error)) <-chan borrowResult {
	ch := make(chan borrowResult, 1)
	go func() {
		var r borrowResult
		defer func() {
			r.panicVal = recover()
			ch <- r
		}()
		r.db, r.err = c.borrow(version, load)
	}()
	return ch
}

// borrowJoined starts n borrowers on a blocking load and returns once one is loading and the rest wait on it.
func borrowJoined(t *testing.T, c *historicalDBCache, version int64, n int, load func() (*memiavl.DB, error)) ([]<-chan borrowResult, *historicalDBLoad) {
	t.Helper()
	pending := make([]<-chan borrowResult, n)
	for i := range pending {
		pending[i] = borrowAsync(c, version, load)
	}
	var call *historicalDBLoad
	require.Eventually(t, func() bool {
		call = loadingCall(c, version)
		return call != nil
	}, 10*time.Second, time.Millisecond, "no borrower started the load")
	waitForWaiters(t, c, call, n-1)
	return pending, call
}

// Concurrent misses for one version must share a single load and see its
// outcome, and a failed load must not stick: the next borrow loads again.
func TestHistoricalDBCacheSingleflight(t *testing.T) {
	store, versions := newTestStore(t, 2)
	t.Cleanup(func() { store.Close() })
	version := versions[0]
	loadOK := store.loaderAt(version)
	errLoad := stderrors.New("load failed")
	const borrowers = 8

	testCases := []struct {
		name       string
		load       func() (*memiavl.DB, error)
		wantErr    error
		wantPanics int // the panic reaches only the borrower that ran the load
	}{
		{"load succeeds", loadOK, nil, 0},
		{"load fails", func() (*memiavl.DB, error) { return nil, errLoad }, errLoad, 0},
		{"load panics", func() (*memiavl.DB, error) { panic("boom") }, errHistoricalDBLoadAborted, 1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newHistoricalDBCache(2, log.NewNopLogger())
			t.Cleanup(func() { require.NoError(t, cache.close()) })

			var loads atomic.Int32
			unblock := make(chan struct{})
			load := gatedLoad(unblock, func() (*memiavl.DB, error) {
				loads.Add(1)
				return tc.load()
			})
			pending, _ := borrowJoined(t, cache, version, borrowers, load)
			close(unblock)

			var panics int
			var shared *pinnedDB
			for _, ch := range pending {
				r := <-ch
				if r.panicVal != nil {
					panics++
					continue
				}
				require.ErrorIs(t, r.err, tc.wantErr)
				if shared == nil {
					shared = r.db
				}
				require.Same(t, shared, r.db, "every borrower must get the one load's result")
				if r.db != nil {
					require.NoError(t, r.db.release())
				}
			}
			require.Equal(t, tc.wantPanics, panics)
			require.Equal(t, int32(1), loads.Load())
			require.Empty(t, cache.loadSem)

			db, err := cache.borrow(version, pinLoad(loadOK))
			require.NoError(t, err)
			require.NoError(t, db.release())
			require.Equal(t, map[int64]int{version: 0}, cachedRefs(cache))
		})
	}
}

// A broken refcount panics under c.mu; the lock must still be released and joined waiters woken.
func TestHistoricalDBCacheRefcountPanicReleasesLock(t *testing.T) {
	const version = 1
	testCases := []struct {
		name    string
		cached  bool // the zero-ref DB is already cached, so lookup panics; otherwise publish does
		waiters int
	}{
		{"lookup of a cached DB", true, 0},
		{"publish of a loaded DB", false, 2},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newHistoricalDBCache(2, log.NewNopLogger())
			if tc.cached {
				// borrow never caches a zero-ref DB, so plant one directly.
				cache.entries = []historicalDBEntry{{version: version, db: &pinnedDB{}}}
			}
			unblock := make(chan struct{})
			load := func() (*pinnedDB, error) {
				<-unblock
				return &pinnedDB{}, nil
			}

			owner := borrowPinnedAsync(cache, version, load)
			var waiters []<-chan borrowResult
			if !tc.cached {
				var call *historicalDBLoad
				require.Eventually(t, func() bool {
					call = loadingCall(cache, version)
					return call != nil
				}, 10*time.Second, time.Millisecond, "the load never started")
				for range tc.waiters {
					waiters = append(waiters, borrowPinnedAsync(cache, version, load))
				}
				waitForWaiters(t, cache, call, tc.waiters)
			}
			close(unblock)

			require.Contains(t, fmt.Sprint((<-owner).panicVal), "retain with refs=0")
			for _, ch := range waiters {
				select {
				case r := <-ch:
					require.Nil(t, r.db)
					require.ErrorIs(t, r.err, errHistoricalDBLoadAborted)
				case <-time.After(10 * time.Second):
					t.Fatal("a waiter never woke after the publish panic")
				}
			}
			require.True(t, cache.mu.TryLock(), "the panic left c.mu held")
			cache.mu.Unlock()
		})
	}
}

func TestHistoricalDBCacheReleasesOutsideLock(t *testing.T) {
	testCases := []struct {
		name        string
		run         func(c *historicalDBCache, borrow func(int64) *pinnedDB, versions []int64) error
		wantRelease int
	}{
		{"insert evicts an unborrowed DB", func(c *historicalDBCache, borrow func(int64) *pinnedDB, versions []int64) error {
			for _, v := range versions {
				if err := borrow(v).release(); err != nil {
					return err
				}
			}
			return nil
		}, 1},
		{"insert evicts a borrowed DB", func(c *historicalDBCache, borrow func(int64) *pinnedDB, versions []int64) error {
			held := borrow(versions[0])
			for _, v := range versions[1:] {
				if err := borrow(v).release(); err != nil {
					return err
				}
			}
			return held.release()
		}, 1},
		{"close", func(c *historicalDBCache, borrow func(int64) *pinnedDB, versions []int64) error {
			for _, v := range versions[:2] {
				if err := borrow(v).release(); err != nil {
					return err
				}
			}
			return c.close()
		}, 2},
		{"invalidate", func(c *historicalDBCache, borrow func(int64) *pinnedDB, versions []int64) error {
			for _, v := range versions[:2] {
				if err := borrow(v).release(); err != nil {
					return err
				}
			}
			return c.invalidate()
		}, 2},
		{"evictBelow", func(c *historicalDBCache, borrow func(int64) *pinnedDB, versions []int64) error {
			for _, v := range versions[:2] {
				if err := borrow(v).release(); err != nil {
					return err
				}
			}
			c.evictBelow(versions[1])
			return nil
		}, 1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			store, versions := newTestStore(t, 3)
			t.Cleanup(func() { store.Close() })
			cache := newHistoricalDBCache(2, log.NewNopLogger())
			released := 0
			cache.releaseDB = func(db *pinnedDB) error {
				require.True(t, cache.mu.TryLock(), "an evicted DB was released while c.mu was held")
				cache.mu.Unlock()
				released++
				return db.release()
			}
			borrow := func(v int64) *pinnedDB {
				db, err := cache.borrow(v, pinLoad(store.loaderAt(v)))
				require.NoError(t, err)
				return db
			}

			require.NoError(t, tc.run(cache, borrow, versions))
			require.Equal(t, tc.wantRelease, released)
			require.NoError(t, cache.close())
		})
	}
}

func TestHistoricalDBCacheWaitersSkipLoaderReleases(t *testing.T) {
	testCases := []struct {
		name     string
		cacheOld bool                             // cache an unborrowed DB first, for the load's insert to evict
		midLoad  func(c *historicalDBCache) error // runs while the load is blocked
		wantErr  error
	}{
		{"insert evicts a cached DB", true, func(*historicalDBCache) error { return nil }, nil},
		{"cache closed mid-load", false, (*historicalDBCache).close, errHistoricalDBCacheClosed},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			store, versions := newTestStore(t, 2)
			t.Cleanup(func() { store.Close() })
			cache := newHistoricalDBCache(1, log.NewNopLogger())
			if tc.cacheOld {
				db, err := cache.borrow(versions[0], pinLoad(store.loaderAt(versions[0])))
				require.NoError(t, err)
				require.NoError(t, db.release())
			}

			// Only the first release blocks: the loader's release after it woke the waiters.
			var once sync.Once
			releasing, unblockRelease := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(unblockRelease) })
			t.Cleanup(unblock) // runs before store.Close, so a failed test doesn't leave the loader blocked
			cache.releaseDB = func(db *pinnedDB) error {
				once.Do(func() {
					close(releasing)
					<-unblockRelease
				})
				return db.release()
			}
			unblockLoad := make(chan struct{})
			pending, _ := borrowJoined(t, cache, versions[1], 2, gatedLoad(unblockLoad, store.loaderAt(versions[1])))
			results := make(chan borrowResult, len(pending))
			for _, ch := range pending {
				go func() { results <- <-ch }()
			}
			require.NoError(t, tc.midLoad(cache))
			close(unblockLoad)

			select {
			case <-releasing:
			case <-time.After(10 * time.Second):
				t.Fatal("the loader never released a DB")
			}
			next := func(msg string) borrowResult {
				select {
				case r := <-results:
					return r
				case <-time.After(10 * time.Second):
					t.Fatal(msg)
					return borrowResult{}
				}
			}
			got := []borrowResult{next("a joined waiter waited on the loader's release")}
			unblock()
			got = append(got, next("the loader never returned"))
			for _, r := range got {
				require.Nil(t, r.panicVal)
				require.ErrorIs(t, r.err, tc.wantErr)
				if r.db != nil {
					require.NoError(t, r.db.release())
				}
			}
			require.NoError(t, cache.close())
		})
	}
}

func TestHistoricalDBCacheCloseMidLoad(t *testing.T) {
	store, versions := newTestStore(t, 2)
	t.Cleanup(func() { store.Close() })
	version := versions[0]
	cache := newHistoricalDBCache(2, log.NewNopLogger())

	var loaded *memiavl.DB
	unblock := make(chan struct{})
	load := gatedLoad(unblock, func() (*memiavl.DB, error) {
		db, err := loadAtVersion(store.dir, store.opts, store.chainId, version)
		loaded = db
		return db, err
	})
	const borrowers = 3
	pending, _ := borrowJoined(t, cache, version, borrowers, load)

	require.NoError(t, cache.close())
	close(unblock)

	for _, ch := range pending {
		r := <-ch
		require.Nil(t, r.panicVal)
		require.ErrorIs(t, r.err, errHistoricalDBCacheClosed)
	}
	require.Empty(t, loaded.Trees(), "a DB no borrower got must be closed")
	require.Empty(t, cache.loadSem)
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
			cache := newHistoricalDBCache(len(versions), log.NewNopLogger())
			t.Cleanup(func() { require.NoError(t, cache.close()) })
			dbs := make([]*pinnedDB, len(versions))
			for i, v := range versions {
				db, err := cache.borrow(v, pinLoad(store.loaderAt(v)))
				require.NoError(t, err)
				dbs[i] = db
			}
			for _, db := range dbs[1:] {
				require.NoError(t, db.release())
			}
			pruned := dbs[0]
			if !tc.borrowed {
				require.NoError(t, pruned.release())
			}

			cache.evictBelow(versions[1])

			require.Equal(t, []int64{versions[2], versions[1]}, cachedVersions(cache), "retained entries keep their LRU order")
			if tc.borrowed {
				require.NotEmpty(t, pruned.db.Trees(), "a borrowed entry must stay open")
				require.NoError(t, pruned.release())
			}
			require.Empty(t, pruned.db.Trees(), "the pruned entry must be closed")
		})
	}
}

func TestHistoricalDBCacheSurfacesReleaseErrors(t *testing.T) {
	testCases := []struct {
		name   string
		drain  func(*historicalDBCache) error
		logged bool
	}{
		{"close returns it", (*historicalDBCache).close, false},
		{"invalidate returns it", (*historicalDBCache).invalidate, false},
		{"evictBelow logs it", func(c *historicalDBCache) error { c.evictBelow(2); return nil }, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			cache := newHistoricalDBCache(1, log.NewLogger(&logs))
			errRelease := stderrors.New("release failed")
			cache.releaseDB = func(*pinnedDB) error { return errRelease }
			cache.insert(1, newPinnedDB(nil, nil))

			err := tc.drain(cache)

			if tc.logged {
				require.NoError(t, err)
				require.Contains(t, logs.String(), errRelease.Error())
			} else {
				require.ErrorIs(t, err, errRelease)
			}
			require.Empty(t, cachedVersions(cache))
		})
	}
}

// memiavl.Load falls back to the latest reachable version for a target past the WAL.
func TestLoadAtVersionRejectsUnreachedHeight(t *testing.T) {
	store, versions := newTestStore(t, 2)
	t.Cleanup(func() { store.Close() })
	latest := versions[len(versions)-1]

	_, err := loadAtVersion(store.dir, store.opts, store.chainId, latest+1)
	require.ErrorContains(t, err, fmt.Sprintf("failed to load state at height %d", latest+1))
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

func (rs *Store) loaderAt(version int64) func() (*memiavl.DB, error) {
	return func() (*memiavl.DB, error) { return loadAtVersion(rs.dir, rs.opts, rs.chainId, version) }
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
