package rootmulti

import (
	stderrors "errors"
	"fmt"
	"sync"

	"github.com/crypto-org-chain/cronos-store/memiavl"

	log "cosmossdk.io/log/v2"
)

const defaultHistoricalDBCacheSize = 4

// historicalDBEntry is a cached DB; the cache holds one of its references while listed.
type historicalDBEntry struct {
	version int64
	db      *pinnedDB
}

// historicalDBCache is a small bounded LRU cache of read-only DBs keyed by version.
type historicalDBCache struct {
	mu        sync.Mutex // never held across a DB release, whose close can take milliseconds
	maxSize   int
	entries   []historicalDBEntry // index 0 is most-recently used
	loading   map[int64]*historicalDBLoad
	closed    bool
	loadSem   chan struct{} // bounds concurrent slow-path loads to maxSize
	logger    log.Logger
	releaseDB func(*pinnedDB) error // replaced in tests to observe or block releases
}

// historicalDBLoad is an in-flight load that concurrent misses for the same
// version wait on instead of each loading their own copy.
type historicalDBLoad struct {
	done    chan struct{}
	waiters int // borrowers joining the loader; each gets a reference on success
	db      *pinnedDB
	err     error
}

var (
	errHistoricalDBCacheClosed = stderrors.New("historicalDBCache: cache is closed")
	errHistoricalDBLoadAborted = stderrors.New("historicalDBCache: load did not complete")
)

func newHistoricalDBCache(maxSize int, logger log.Logger) *historicalDBCache {
	if maxSize <= 0 {
		maxSize = defaultHistoricalDBCacheSize
	}
	return &historicalDBCache{
		maxSize:   maxSize,
		loading:   make(map[int64]*historicalDBLoad),
		loadSem:   make(chan struct{}, maxSize),
		logger:    logger,
		releaseDB: (*pinnedDB).release,
	}
}

// lookup moves version's entry to the front (MRU) and takes a reference on it.
// Caller must hold c.mu.
func (c *historicalDBCache) lookup(version int64) *pinnedDB {
	for i, e := range c.entries {
		if e.version == version {
			e.db.retain(1)
			copy(c.entries[1:i+1], c.entries[0:i])
			c.entries[0] = e
			return e.db
		}
	}
	return nil
}

// borrow returns version's DB with a reference the caller must release, loading it
// if it is not cached. Concurrent misses for one version share a single load.
// load returns a DB holding one reference, which goes to the first borrower; the cache adds its own when it lists the DB.
// load must return a non-nil DB when err is nil.
func (c *historicalDBCache) borrow(version int64, load func() (*pinnedDB, error)) (*pinnedDB, error) {
	db, call, own, err := c.claim(version)
	switch {
	case err != nil || db != nil:
		return db, err
	case own:
		c.fill(version, call, load)
	default:
		<-call.done
	}
	return call.db, call.err
}

// claim returns the cached DB, or the in-flight load to wait on; own means the caller must run that load.
func (c *historicalDBCache) claim(version int64) (*pinnedDB, *historicalDBLoad, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, nil, false, errHistoricalDBCacheClosed
	}
	if db := c.lookup(version); db != nil {
		return db, nil, false, nil
	}
	if call, ok := c.loading[version]; ok {
		call.waiters++
		return nil, call, false, nil
	}
	call := &historicalDBLoad{done: make(chan struct{})}
	c.loading[version] = call
	return nil, call, true, nil
}

// fill loads outside c.mu so slow I/O doesn't block other borrowers, and
// publishes the result to every waiter even if load panics.
func (c *historicalDBCache) fill(version int64, call *historicalDBLoad, load func() (*pinnedDB, error)) {
	var db *pinnedDB
	// Both start as aborted: loadErr survives a load panic, call.err a publish panic.
	loadErr := errHistoricalDBLoadAborted
	call.err = errHistoricalDBLoadAborted
	defer func() {
		toRelease := c.publish(version, call, db, loadErr)
		if call.db == nil && db != nil {
			toRelease = append(toRelease, db) // the load's own reference to a DB nobody got
		}
		c.releaseLogged(toRelease...)
	}()

	// Cap concurrent loads at maxSize so a burst of distinct-version queries
	// can't fan out unbounded fd/mmap usage; excess loaders queue here.
	c.loadSem <- struct{}{}
	defer func() { <-c.loadSem }()

	db, loadErr = load()
}

// publish sets call's result and wakes its waiters, even on panic. It caches db unless the load failed,
// the cache closed, or the load was invalidated, and returns the DB insert evicted, if any, to release after unlocking c.mu.
func (c *historicalDBCache) publish(version int64, call *historicalDBLoad, db *pinnedDB, loadErr error) (evicted []*pinnedDB) {
	defer close(call.done) // after the unlock, so waiters never wait on the releases that follow
	c.mu.Lock()
	defer c.mu.Unlock()
	// Removing the load and inserting the entry under one lock means later
	// borrowers either joined call (counted in waiters) or will find the entry.
	current := c.loading[version] == call // false only when invalidate dropped this load; the slot may now hold a fresh one
	if current {
		delete(c.loading, version)
	}
	switch {
	case loadErr != nil: // borrowers get the error; nothing to publish
		call.err = loadErr
	case c.closed:
		call.err = errHistoricalDBCacheClosed
	case !current:
		// invalidated mid-load: this DB may map unlinked files, so only its borrowers get it.
		db.retain(call.waiters)
		call.db, call.err = db, nil
	default:
		db.retain(1 + call.waiters)
		evicted = c.insert(version, db)
		call.db, call.err = db, nil
	}
	return evicted
}

// insert evicts the LRU entry when full and returns its DB, to release after unlocking c.mu. Caller must hold c.mu.
func (c *historicalDBCache) insert(version int64, db *pinnedDB) (evicted []*pinnedDB) {
	if len(c.entries) >= c.maxSize {
		evicted = []*pinnedDB{c.entries[len(c.entries)-1].db}
		c.entries = c.entries[:len(c.entries)-1]
	}
	c.entries = append([]historicalDBEntry{{version: version, db: db}}, c.entries...)
	return evicted
}

// close drains the cache and rejects later borrows.
func (c *historicalDBCache) close() error {
	c.mu.Lock()
	c.closed = true
	evicted := c.evictLocked(evictAll)
	c.mu.Unlock()
	return c.releaseAll(evicted...)
}

// invalidate drains the cache and makes in-flight loads serve their result uncached,
// for when the directory the DBs are mapped over is being replaced.
func (c *historicalDBCache) invalidate() error {
	c.mu.Lock()
	clear(c.loading) // later borrowers start a fresh load instead of joining one over the old files
	evicted := c.evictLocked(evictAll)
	c.mu.Unlock()
	return c.releaseAll(evicted...)
}

// evictBelow drops heights below earliest, which reads reject, so they stop pinning deleted snapshot files.
func (c *historicalDBCache) evictBelow(earliest int64) {
	c.mu.Lock()
	evicted := c.evictLocked(func(e historicalDBEntry) bool { return e.version < earliest })
	c.mu.Unlock()
	if err := c.releaseAll(evicted...); err != nil {
		c.logger.Error("failed to close pruned historical DB", "err", err)
	}
}

func evictAll(historicalDBEntry) bool { return true }

// evictLocked unlists the entries drop selects and returns their DBs, to release after unlocking c.mu.
func (c *historicalDBCache) evictLocked(drop func(historicalDBEntry) bool) []*pinnedDB {
	var evicted []*pinnedDB
	kept := c.entries[:0]
	for _, e := range c.entries {
		if drop(e) {
			evicted = append(evicted, e.db)
		} else {
			kept = append(kept, e)
		}
	}
	clear(c.entries[len(kept):])
	c.entries = kept
	return evicted
}

// releaseLogged is releaseAll for callers that can't act on a close error.
func (c *historicalDBCache) releaseLogged(dbs ...*pinnedDB) {
	if err := c.releaseAll(dbs...); err != nil {
		c.logger.Error("failed to close read-only DB", "err", err)
	}
}

// releaseAll drops one reference to each DB, even after an error; a borrowed one closes on its last release.
func (c *historicalDBCache) releaseAll(dbs ...*pinnedDB) error {
	var errs []error
	for _, db := range dbs {
		errs = append(errs, c.releaseDB(db))
	}
	return stderrors.Join(errs...)
}

// loadAtVersion loads a read-only memiavl DB pinned to version, rejecting
// memiavl.Load's silent fallback to the latest reachable version.
func loadAtVersion(dir string, opts memiavl.Options, chainId string, version int64) (*memiavl.DB, error) {
	opts.TargetVersion = uint32(version)
	opts.ReadOnly = true
	// historicalDBCache's LRU can close this DB, unmapping its snapshot, while a caller still holds a ResponseQuery referencing it.
	opts.ZeroCopy = false
	db, err := memiavl.Load(dir, opts, chainId)
	if err != nil {
		return nil, err
	}
	if actual := db.Version(); actual != version {
		_ = db.Close()
		return nil, fmt.Errorf("failed to load state at height %d; latest height is %d", version, actual)
	}
	return db, nil
}
