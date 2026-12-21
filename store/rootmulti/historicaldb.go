package rootmulti

import (
	stderrors "errors"
	"fmt"
	"sync"

	"github.com/crypto-org-chain/cronos-store/memiavl"
)

const defaultHistoricalDBCacheSize = 4

// historicalDBEntry is a cached read-only *memiavl.DB, ref-counted so it's
// only closed once every borrow() has a matching release().
type historicalDBEntry struct {
	version int64
	db      *memiavl.DB
	refs    int  // active borrows
	evicted bool // removed from the LRU index but still held by a borrow
}

// historicalDBCache is a small bounded LRU cache of read-only *memiavl.DB
// instances keyed by version.
type historicalDBCache struct {
	mu      sync.Mutex
	maxSize int
	entries []*historicalDBEntry // index 0 is most-recently used
	loading map[int64]*historicalDBLoad
	closed  bool
	loadSem chan struct{} // bounds concurrent slow-path loads to maxSize
}

// historicalDBLoad is an in-flight load that concurrent misses for the same
// version wait on instead of each loading their own copy.
type historicalDBLoad struct {
	done    chan struct{}
	waiters int // borrowers joining the loader; each gets a ref on success
	entry   *historicalDBEntry
	err     error
}

var (
	errHistoricalDBCacheClosed = stderrors.New("historicalDBCache: cache is closed")
	errHistoricalDBLoadAborted = stderrors.New("historicalDBCache: load did not complete")
)

func newHistoricalDBCache(maxSize int) *historicalDBCache {
	if maxSize <= 0 {
		maxSize = defaultHistoricalDBCacheSize
	}
	return &historicalDBCache{
		maxSize: maxSize,
		loading: make(map[int64]*historicalDBLoad),
		loadSem: make(chan struct{}, maxSize),
	}
}

// lookup returns the cached entry for version and moves it to the front
// (MRU), incrementing its ref count. Returns nil if not cached. Caller must
// hold c.mu.
func (c *historicalDBCache) lookup(version int64) *historicalDBEntry {
	for i, e := range c.entries {
		if e.version == version {
			e.refs++
			copy(c.entries[1:i+1], c.entries[0:i]) // move to front (MRU)
			c.entries[0] = e
			return e
		}
	}
	return nil
}

// borrow returns the cached entry for version, loading it via load() if it is
// not already cached. Concurrent misses for one version share a single load.
// The caller MUST call release() when done. load must return a non-nil DB when err is nil.
func (c *historicalDBCache) borrow(version int64, load func() (*memiavl.DB, error)) (*historicalDBEntry, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errHistoricalDBCacheClosed
	}
	if e := c.lookup(version); e != nil {
		c.mu.Unlock()
		return e, nil
	}
	if call, ok := c.loading[version]; ok {
		call.waiters++
		c.mu.Unlock()
		<-call.done
		return call.entry, call.err
	}
	call := &historicalDBLoad{done: make(chan struct{})}
	c.loading[version] = call
	c.mu.Unlock()

	c.fill(version, call, load)
	return call.entry, call.err
}

// fill loads outside c.mu so slow I/O doesn't block other borrowers, and
// publishes the result to every waiter even if load panics.
func (c *historicalDBCache) fill(version int64, call *historicalDBLoad, load func() (*memiavl.DB, error)) {
	var db *memiavl.DB
	call.err = errHistoricalDBLoadAborted // kept if load panics
	defer func() {
		c.mu.Lock()
		// Removing the load and inserting the entry under one lock means later
		// borrowers either joined call (counted in waiters) or will find the entry.
		current := c.loading[version] == call // only invalidate removes another call's entry
		if current {
			delete(c.loading, version)
		}
		refs := 1 + call.waiters
		switch {
		case call.err != nil:
		case c.closed:
			call.err = errHistoricalDBCacheClosed
		case !current:
			// invalidated mid-load: this DB may map unlinked files, so only its waiters get it.
			call.entry = &historicalDBEntry{version: version, db: db, refs: refs, evicted: true}
		default:
			call.entry = c.insert(version, db, refs)
		}
		c.mu.Unlock()
		if call.entry == nil && db != nil {
			_ = db.Close()
		}
		close(call.done)
	}()

	// Cap concurrent loads at maxSize so a burst of distinct-version queries
	// can't fan out unbounded fd/mmap usage; excess loaders queue here.
	c.loadSem <- struct{}{}
	defer func() { <-c.loadSem }()

	db, call.err = load()
}

// insert evicts the LRU entry when full. Caller must hold c.mu.
func (c *historicalDBCache) insert(version int64, db *memiavl.DB, refs int) *historicalDBEntry {
	if len(c.entries) >= c.maxSize {
		oldest := c.entries[len(c.entries)-1]
		c.entries = c.entries[:len(c.entries)-1]
		oldest.evicted = true
		if oldest.refs == 0 {
			_ = oldest.db.Close()
		}
		// if refs > 0, release() closes it once the last borrower is done.
	}

	entry := &historicalDBEntry{version: version, db: db, refs: refs}
	c.entries = append([]*historicalDBEntry{entry}, c.entries...) // prepend as MRU
	return entry
}

// release decrements the ref count and closes the DB if it was evicted and
// this was the last borrow.
func (c *historicalDBCache) release(e *historicalDBEntry) {
	if e == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.refs <= 0 {
		panic(fmt.Sprintf("historicalDBCache: release called on entry with refs=%d", e.refs))
	}
	e.refs--
	if e.refs == 0 && e.evicted {
		_ = e.db.Close()
	}
}

// close drains the cache; entries still borrowed are closed by release() once
// their last borrower is done.
func (c *historicalDBCache) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.evictAllLocked()
}

// invalidate drains the cache and makes in-flight loads serve their result uncached,
// for when the directory the DBs are mapped over is being replaced.
func (c *historicalDBCache) invalidate() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.loading) // later borrowers start a fresh load instead of joining one over the old files
	return c.evictAllLocked()
}

// evictAllLocked closes unborrowed entries; borrowed ones close on release.
func (c *historicalDBCache) evictAllLocked() error {
	var errs []error
	for _, e := range c.entries {
		e.evicted = true
		if e.refs == 0 {
			if err := e.db.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	c.entries = nil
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
