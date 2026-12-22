package rootmulti

import (
	stderrors "errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/crypto-org-chain/cronos-store/memiavl"
	"github.com/crypto-org-chain/cronos-store/store/cachemulti"
	"github.com/crypto-org-chain/cronos-store/store/memiavlstore"

	"cosmossdk.io/errors"
	log "cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/store/v2/listenkv"
	"github.com/cosmos/cosmos-sdk/store/v2/mem"
	pruningtypes "github.com/cosmos/cosmos-sdk/store/v2/pruning/types"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	"github.com/cosmos/cosmos-sdk/store/v2/transient"
	"github.com/cosmos/cosmos-sdk/store/v2/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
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
	mu      sync.Mutex // never held across a DB close, which can take milliseconds
	maxSize int
	entries []*historicalDBEntry // index 0 is most-recently used
	loading map[int64]*historicalDBLoad
	closed  bool
	loadSem chan struct{} // bounds concurrent slow-path loads to maxSize
	logger  log.Logger
	closeDB func(*memiavl.DB) error // replaced in tests to check closes happen outside c.mu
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

func newHistoricalDBCache(maxSize int, logger log.Logger) *historicalDBCache {
	if maxSize <= 0 {
		maxSize = defaultHistoricalDBCacheSize
	}
	return &historicalDBCache{
		maxSize: maxSize,
		loading: make(map[int64]*historicalDBLoad),
		loadSem: make(chan struct{}, maxSize),
		logger:  logger,
		closeDB: (*memiavl.DB).Close,
	}
}

// closeLogged logs instead of returning: a housekeeping close is not the outcome of the call that triggers it.
func (c *historicalDBCache) closeLogged(db *memiavl.DB) {
	if err := c.closeDB(db); err != nil {
		c.logger.Error("failed to close historical DB", "err", err)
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
	var db, unborrowed *memiavl.DB
	call.err = errHistoricalDBLoadAborted // kept if load panics
	defer func() {
		c.mu.Lock()
		// Removing the load and inserting the entry under one lock means later
		// borrowers either joined call (counted in waiters) or will find the entry.
		current := c.loading[version] == call // false only when invalidate dropped this load; the slot may now hold a fresh one
		if current {
			delete(c.loading, version)
		}
		refs := 1 + call.waiters
		switch {
		case call.err != nil: // borrowers get the error; nothing to publish
		case c.closed:
			call.err = errHistoricalDBCacheClosed
		case !current:
			// invalidated mid-load: this DB may map unlinked files, so only its waiters get it.
			call.entry = &historicalDBEntry{version: version, db: db, refs: refs, evicted: true}
		default:
			call.entry, unborrowed = c.insert(version, db, refs)
		}
		c.mu.Unlock()
		close(call.done) // waiters don't wait on the closes below
		if call.entry == nil && db != nil {
			c.closeLogged(db)
		}
		if unborrowed != nil {
			c.closeLogged(unborrowed)
		}
	}()

	// Cap concurrent loads at maxSize so a burst of distinct-version queries
	// can't fan out unbounded fd/mmap usage; excess loaders queue here.
	c.loadSem <- struct{}{}
	defer func() { <-c.loadSem }()

	db, call.err = load()
}

// insert evicts the LRU entry when full and returns its DB if unborrowed, to close after unlocking c.mu. Caller must hold c.mu.
func (c *historicalDBCache) insert(version int64, db *memiavl.DB, refs int) (entry *historicalDBEntry, unborrowed *memiavl.DB) {
	if len(c.entries) >= c.maxSize {
		oldest := c.entries[len(c.entries)-1]
		c.entries = c.entries[:len(c.entries)-1]
		oldest.evicted = true
		if oldest.refs == 0 {
			unborrowed = oldest.db
		}
	}

	entry = &historicalDBEntry{version: version, db: db, refs: refs}
	c.entries = append([]*historicalDBEntry{entry}, c.entries...) // prepend as MRU
	return entry, unborrowed
}

// release decrements the ref count and closes the DB if it was evicted and
// this was the last borrow.
func (c *historicalDBCache) release(e *historicalDBEntry) {
	if e == nil {
		return
	}
	if c.unref(e) {
		c.closeLogged(e.db)
	}
}

// unref drops a borrow and reports whether the entry's DB is now evicted and unborrowed, so the caller closes it.
func (c *historicalDBCache) unref(e *historicalDBEntry) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.refs <= 0 {
		panic(fmt.Sprintf("historicalDBCache: release called on entry with refs=%d", e.refs))
	}
	e.refs--
	return e.refs == 0 && e.evicted
}

// close drains the cache; entries still borrowed are closed by release() once
// their last borrower is done.
func (c *historicalDBCache) close() error {
	c.mu.Lock()
	c.closed = true
	unborrowed := c.evictLocked(evictAll)
	c.mu.Unlock()
	return c.closeAll(unborrowed)
}

// invalidate drains the cache and makes in-flight loads serve their result uncached,
// for when the directory the DBs are mapped over is being replaced.
func (c *historicalDBCache) invalidate() error {
	c.mu.Lock()
	clear(c.loading) // later borrowers start a fresh load instead of joining one over the old files
	unborrowed := c.evictLocked(evictAll)
	c.mu.Unlock()
	return c.closeAll(unborrowed)
}

// evictBelow drops heights below earliest, which reads reject, so they stop pinning deleted snapshot files.
func (c *historicalDBCache) evictBelow(earliest int64) {
	c.mu.Lock()
	unborrowed := c.evictLocked(func(e *historicalDBEntry) bool { return e.version < earliest })
	c.mu.Unlock()
	if err := c.closeAll(unborrowed); err != nil {
		c.logger.Error("failed to close pruned historical DB", "err", err)
	}
}

func evictAll(*historicalDBEntry) bool { return true }

// evictLocked removes the entries drop selects and returns the unborrowed DBs, to close after unlocking c.mu.
func (c *historicalDBCache) evictLocked(drop func(*historicalDBEntry) bool) []*memiavl.DB {
	var unborrowed []*memiavl.DB
	kept := c.entries[:0]
	for _, e := range c.entries {
		if !drop(e) {
			kept = append(kept, e)
			continue
		}
		e.evicted = true
		if e.refs == 0 {
			unborrowed = append(unborrowed, e.db)
		}
	}
	clear(c.entries[len(kept):])
	c.entries = kept
	return unborrowed
}

// closeAll closes every DB even if one fails, so an error doesn't leak the rest.
func (c *historicalDBCache) closeAll(dbs []*memiavl.DB) error {
	var errs []error
	for _, db := range dbs {
		errs = append(errs, c.closeDB(db))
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

// querySnapshot is a copy-on-write view of committed state; latest-height reads
// use it instead of rs.db, which Commit mutates in place.
type querySnapshot struct {
	// a copy of rs.db, so it stays open after rs.db closes, until refs reaches zero.
	db             *memiavl.DB
	lastCommitInfo *types.CommitInfo
	// rs.stores when published; a reload replaces that field but never mutates the map.
	stores map[types.StoreKey]types.CommitStore
	// one for the publish slot plus one per reader; db is closed at zero.
	refs atomic.Int64
}

func newQuerySnapshot(db *memiavl.DB, lastCommitInfo *types.CommitInfo, stores map[types.StoreKey]types.CommitStore) *querySnapshot {
	snap := &querySnapshot{db: db, lastCommitInfo: lastCommitInfo, stores: stores}
	snap.refs.Store(1)
	return snap
}

func (s *querySnapshot) release() error {
	if s.refs.Add(-1) == 0 {
		return s.db.Close()
	}
	return nil
}

const CommitInfoFileName = "commit_infos"

var (
	_ types.CommitMultiStore = (*Store)(nil)
	_ types.Queryable        = (*Store)(nil)
)

type Store struct {
	dir     string
	db      *memiavl.DB
	logger  log.Logger
	chainId string

	storesParams map[types.StoreKey]storeParams
	keysByName   map[string]types.StoreKey
	stores       map[types.StoreKey]types.CommitStore
	listeners    map[types.StoreKey]*types.MemoryListener

	opts memiavl.Options

	// sdk46Compact defines if the root hash is compatible with cosmos-sdk 0.46 and before.
	sdk46Compact bool
	// it's more efficient to export snapshot versions, we can filter out the non-snapshot versions
	supportExportNonSnapshotVersion bool

	historicalDBCache *historicalDBCache
	querySnapshot     atomic.Pointer[querySnapshot]
}

func NewStore(dir string, logger log.Logger, sdk46Compact, supportExportNonSnapshotVersion bool, chainId string) *Store {
	return &Store{
		dir:                             dir,
		logger:                          logger,
		sdk46Compact:                    sdk46Compact,
		supportExportNonSnapshotVersion: supportExportNonSnapshotVersion,

		storesParams: make(map[types.StoreKey]storeParams),
		keysByName:   make(map[string]types.StoreKey),
		stores:       make(map[types.StoreKey]types.CommitStore),
		listeners:    make(map[types.StoreKey]*types.MemoryListener),
		chainId:      chainId,

		historicalDBCache: newHistoricalDBCache(defaultHistoricalDBCacheSize, logger),
	}
}

func (rs *Store) publishQuerySnapshot() *types.CommitInfo {
	// no cache: concurrent queries would contend on its shard locks, and every block would rebuild it.
	// zero-copy follows rs.db: results stay mapped while the DB or a reader holds their generation; the DB drops it one reload after retiring it, or on close.
	db := rs.db.CopyWithCacheSize(0)
	info := rs.commitInfoFromDB(db)
	rs.replaceQuerySnapshot(newQuerySnapshot(db, info, rs.stores))
	return info
}

func (rs *Store) commitInfoFromDB(db *memiavl.DB) *types.CommitInfo {
	if db.Version() == 0 {
		return &types.CommitInfo{}
	}
	return rs.sdkCommitInfo(db.LastCommitInfo())
}

func (rs *Store) sdkCommitInfo(info *memiavl.CommitInfo) *types.CommitInfo {
	commitInfo := convertCommitInfo(info)
	// to keep the root hash compatible with cosmos-sdk 0.46
	if rs.sdk46Compact {
		commitInfo = amendCommitInfo(commitInfo, rs.storesParams)
	}
	return commitInfo
}

// replaceQuerySnapshot publishes snap (nil to unpublish) and drops the slot's
// reference on the previous one; readers still holding it keep it mapped.
func (rs *Store) replaceQuerySnapshot(snap *querySnapshot) {
	if old := rs.querySnapshot.Swap(snap); old != nil {
		rs.releaseQuerySnapshot(old)
	}
}

func (rs *Store) releaseQuerySnapshot(snap *querySnapshot) {
	if err := snap.release(); err != nil {
		rs.logger.Error("failed to close query snapshot", "err", err)
	}
}

// acquireQuerySnapshot returns the published snapshot with a reference the
// caller must release, or nil when none is published.
func (rs *Store) acquireQuerySnapshot() *querySnapshot {
	for {
		snap := rs.querySnapshot.Load()
		if snap == nil {
			return nil
		}
		for n := snap.refs.Load(); n > 0; n = snap.refs.Load() {
			if snap.refs.CompareAndSwap(n, n+1) {
				return snap
			}
		}
		// released between Load and CompareAndSwap: a newer one, or nil on close, is published.
	}
}

func (rs *Store) latestCommitInfo() *types.CommitInfo {
	if snap := rs.querySnapshot.Load(); snap != nil {
		return snap.lastCommitInfo
	}
	return nil
}

// flush writes all the pending change sets to memiavl tree.
func (rs *Store) flush() error {
	var changeSets []*memiavl.NamedChangeSet
	for key := range rs.stores {
		// it'll unwrap the inter-block cache
		store := rs.GetCommitStore(key)
		if memiavlStore, ok := store.(*memiavlstore.Store); ok {
			cs := memiavlStore.PopChangeSet()
			if len(cs.Pairs) > 0 {
				changeSets = append(changeSets, &memiavl.NamedChangeSet{
					Name:      key.Name(),
					Changeset: cs,
				})
			}
		}
	}
	sort.SliceStable(changeSets, func(i, j int) bool {
		return changeSets[i].Name < changeSets[j].Name
	})

	return rs.db.ApplyChangeSets(changeSets)
}

// WorkingHash returns the app hash of the working tree,
//
// Implements interface Committer.
func (rs *Store) WorkingHash() []byte {
	if err := rs.flush(); err != nil {
		panic(err)
	}
	return rs.sdkCommitInfo(rs.db.WorkingCommitInfo()).Hash()
}

// Commit Implements interface Committer
func (rs *Store) Commit() types.CommitID {
	if err := rs.flush(); err != nil {
		panic(err)
	}

	for _, store := range rs.stores {
		if store.GetStoreType() != types.StoreTypeIAVL {
			_ = store.Commit()
		}
	}

	_, err := rs.db.Commit()
	if err != nil {
		panic(err)
	}

	// the underlying memiavl tree might be reloaded, update the tree.
	for key := range rs.stores {
		store := rs.stores[key]
		if store.GetStoreType() == types.StoreTypeIAVL {
			store.(*memiavlstore.Store).SetTree(rs.db.TreeByName(key.Name()))
		}
	}

	info := rs.publishQuerySnapshot()
	// memiavl prunes in the background, so a pruned height's DB is evicted by the first commit after pruning finishes.
	rs.historicalDBCache.evictBelow(rs.earliestVersion(rs.db))
	return info.CommitID()
}

func (rs *Store) Close() error {
	return stderrors.Join(rs.closeDB(), rs.historicalDBCache.close())
}

// closeDB is a no-op once rs.db is nil (repeat Close, failed reload).
func (rs *Store) closeDB() error {
	// readers still holding the snapshot keep its trees mapped past this close.
	rs.replaceQuerySnapshot(nil)
	if rs.db == nil {
		return nil
	}

	err := rs.db.Close()
	rs.db = nil
	return err
}

// closeDBForReload releases the current db, the mounted stores and every cached
// historical db so a replacement can be loaded over the same directory. They are
// dropped even when closing fails, so a retry can proceed.
func (rs *Store) closeDBForReload() error {
	err := rs.closeDBAndHistory()
	rs.stores = nil
	return err
}

func (rs *Store) closeDBAndHistory() error {
	// cached historical DBs would keep serving a history a restore or rollback unlinks.
	return stderrors.Join(rs.closeDB(), rs.historicalDBCache.invalidate())
}

// LastCommitID Implements interface Committer
//
// Without a snapshot (before load, after Close or a failed reload) the version
// comes from disk and the CommitID has no hash; version 0 would make CometBFT
// replay from genesis.
func (rs *Store) LastCommitID() types.CommitID {
	lastCommitInfo := rs.latestCommitInfo()
	if lastCommitInfo == nil {
		v, err := memiavl.GetLatestVersion(rs.dir)
		if err != nil {
			panic(fmt.Errorf("failed to get latest version: %w", err))
		}
		return types.CommitID{Version: v}
	}

	return lastCommitInfo.CommitID()
}

// SetPruning Implements interface Committer
func (rs *Store) SetPruning(pruningtypes.PruningOptions) {
}

// SetMetrics is a noop as metrics support was removed in store/v2
func (rs *Store) SetMetrics(_ interface{}) {
}

// GetPruning Implements interface Committer
func (rs *Store) GetPruning() pruningtypes.PruningOptions {
	return pruningtypes.NewPruningOptions(pruningtypes.PruningDefault)
}

// GetStoreType Implements interface Store
func (rs *Store) GetStoreType() types.StoreType {
	return types.StoreTypeMulti
}

// CacheWrap Implements interface CacheWrapper
func (rs *Store) CacheWrap() types.CacheWrap {
	return rs.CacheMultiStore().(types.CacheWrap)
}

// CacheWrapWithTrace Implements interface CacheWrapper
func (rs *Store) CacheWrapWithTrace(_ io.Writer, _ interface{}) types.CacheWrap {
	return rs.CacheWrap()
}

// CacheMultiStore Implements interface MultiStore
func (rs *Store) CacheMultiStore() types.CacheMultiStore {
	stores := make(map[types.StoreKey]types.CacheWrapper)
	for k, v := range rs.stores {
		store := types.CacheWrapper(v)
		if kv, ok := store.(types.KVStore); ok {
			// Wire the listenkv.Store to allow listeners to observe the writes from the cache store,
			// set same listeners on cache store will observe duplicated writes.
			if rs.ListeningEnabled(k) {
				store = listenkv.NewStore(kv, k, rs.listeners[k])
			}
		}
		stores[k] = store
	}
	return cachemulti.NewStore(stores, nil, nil, nil)
}

func (rs *Store) cacheMultiStoreFromDB(db *memiavl.DB, mounted map[types.StoreKey]types.CommitStore, release func() error) types.CacheMultiStore {
	closer := newQueryCloser(release, rs.logger)
	stores := make(map[types.StoreKey]types.CacheWrapper)

	// add the transient/mem stores registered in current app.
	for k, store := range mounted {
		if store.GetStoreType() != types.StoreTypeIAVL {
			stores[k] = store
		}
	}

	// a historical db may hold trees a later StoreUpgrade deleted or renamed;
	// skip those, there's no current StoreKey for them.
	for _, tree := range db.Trees() {
		key, ok := rs.keysByName[tree.Name]
		if !ok {
			continue
		}
		stores[key] = pinnedStore{Store: memiavlstore.New(tree.Tree, rs.logger), pin: closer}
	}

	return cachemulti.NewStore(stores, nil, nil, closer)
}

// CacheMultiStoreWithVersion Implements interface MultiStore
// used to createQueryContext, abci_query or grpc query service.
//
// version == 0 means the latest committed snapshot, not the live working state.
func (rs *Store) CacheMultiStoreWithVersion(version int64) (types.CacheMultiStore, error) {
	snap, mounted, err := rs.acquireForVersion(version)
	if err != nil {
		return nil, err
	}
	if snap != nil {
		// the caller's Close releases the snapshot, so it outlives later reloads.
		return rs.cacheMultiStoreFromDB(snap.db, mounted, snap.release), nil
	}
	entry, err := rs.borrowHistoricalDB(version)
	if err != nil {
		return nil, err
	}
	release := func() error {
		rs.historicalDBCache.release(entry)
		return nil
	}
	return rs.cacheMultiStoreFromDB(entry.db, mounted, release), nil
}

func (rs *Store) borrowHistoricalDB(version int64) (*historicalDBEntry, error) {
	return rs.historicalDBCache.borrow(version, func() (*memiavl.DB, error) {
		return loadAtVersion(rs.dir, rs.opts, rs.chainId, version)
	})
}

// acquireForVersion returns the published snapshot, with a reference to release, when
// version is 0 or its height, a nil snapshot for an older retained height, which callers
// load from disk, and an error for any other height. mounted is the snapshot's stores.
func (rs *Store) acquireForVersion(version int64) (*querySnapshot, map[types.StoreKey]types.CommitStore, error) {
	snap := rs.acquireQuerySnapshot()
	if snap == nil {
		return nil, nil, errors.Wrap(sdkerrors.ErrInvalidRequest, "store is not loaded")
	}
	latest := snap.lastCommitInfo.Version
	if version == 0 || version == latest {
		return snap, snap.stores, nil
	}
	mounted, earliest := snap.stores, rs.earliestVersion(snap.db)
	// a historical load can queue; don't keep the latest generation mapped meanwhile.
	rs.releaseQuerySnapshot(snap)
	// reject before borrowing so an unservable height never waits for a load slot; with earliest
	// unreadable (0), a pruned height falls through to a load that rejects it.
	if version < earliest || version > latest {
		return nil, nil, errors.Wrapf(sdkerrors.ErrInvalidHeight, "height %d is outside the retained range %d..%d", version, earliest, latest)
	}
	return nil, mounted, nil
}

// GetStore Implements interface MultiStore
func (rs *Store) GetStore(key types.StoreKey) types.Store {
	s, ok := rs.stores[key]
	if !ok {
		panic(fmt.Sprintf("store does not exist for key: %s", key.Name()))
	}
	return s
}

// GetKVStore Implements interface MultiStore
func (rs *Store) GetKVStore(key types.StoreKey) types.KVStore {
	s, ok := rs.GetStore(key).(types.KVStore)
	if !ok {
		panic(fmt.Sprintf("store with key %v is not KVStore", key))
	}
	return s
}

// TracingEnabled Implements interface MultiStore
func (rs *Store) TracingEnabled() bool {
	return false
}

// SetTracer Implements interface MultiStore
func (rs *Store) SetTracer(_ io.Writer) types.MultiStore {
	return rs
}

// SetTracingContext Implements interface MultiStore
func (rs *Store) SetTracingContext(_ interface{}) types.MultiStore {
	return rs
}

// LatestVersion Implements interface MultiStore
func (rs *Store) LatestVersion() int64 {
	info := rs.latestCommitInfo()
	if info == nil {
		return 0
	}
	return info.Version
}

// EarliestVersion Implements interface CommitMultiStore
func (rs *Store) EarliestVersion() int64 {
	snap := rs.acquireQuerySnapshot()
	if snap == nil {
		return 0
	}
	defer rs.releaseQuerySnapshot(snap)
	return rs.earliestVersion(snap.db)
}

// earliestVersion is 0 when it can't be read.
func (rs *Store) earliestVersion(db *memiavl.DB) int64 {
	// memiavl prunes WAL entries up to the earliest retained snapshot, so the
	// earliest queryable version is the version of that snapshot.
	v, err := db.EarliestVersion()
	if err != nil {
		rs.logger.Error("failed to get earliest version", "err", err)
		return 0
	}
	return v
}

// PruneSnapshotHeight Implements interface Snapshotter
// not needed, memiavl manage its own snapshot/pruning strategy
func (rs *Store) PruneSnapshotHeight(height int64) {
}

// SetSnapshotInterval Implements interface Snapshotter
// not needed, memiavl manage its own snapshot/pruning strategy
func (rs *Store) SetSnapshotInterval(snapshotInterval uint64) {
}

// MountStoreWithDB Implements interface CommitMultiStore
func (rs *Store) MountStoreWithDB(key types.StoreKey, typ types.StoreType, _ dbm.DB) {
	if key == nil {
		panic("MountIAVLStore() key cannot be nil")
	}
	if _, ok := rs.storesParams[key]; ok {
		panic(fmt.Sprintf("store duplicate store key %v", key))
	}
	if _, ok := rs.keysByName[key.Name()]; ok {
		panic(fmt.Sprintf("store duplicate store key name %v", key))
	}
	rs.storesParams[key] = newStoreParams(key, typ)
	rs.keysByName[key.Name()] = key
}

// GetCommitStore Implements interface CommitMultiStore
func (rs *Store) GetCommitStore(key types.StoreKey) types.CommitStore {
	return rs.stores[key]
}

// GetCommitKVStore Implements interface CommitMultiStore
func (rs *Store) GetCommitKVStore(key types.StoreKey) types.CommitKVStore {
	store, ok := rs.GetCommitStore(key).(types.CommitKVStore)
	if !ok {
		panic(fmt.Sprintf("store with key %v is not CommitKVStore", key))
	}

	return store
}

// LoadLatestVersion Implements interface CommitMultiStore
// used by normal node startup.
func (rs *Store) LoadLatestVersion() error {
	return rs.LoadVersionAndUpgrade(0, nil)
}

// LoadLatestVersionAndUpgrade Implements interface CommitMultiStore
func (rs *Store) LoadLatestVersionAndUpgrade(upgrades *types.StoreUpgrades) error {
	return rs.LoadVersionAndUpgrade(0, upgrades)
}

// LoadVersionAndUpgrade Implements interface CommitMultiStore
// used by node startup with UpgradeStoreLoader
//
// A loaded store is closed before loading, since memiavl.Load needs the directory
// lock it holds; if loading then fails, the Store is left unloaded.
func (rs *Store) LoadVersionAndUpgrade(version int64, upgrades *types.StoreUpgrades) error {
	if version > math.MaxUint32 {
		return fmt.Errorf("version overflows uint32: %d", version)
	}

	storesKeys := make([]types.StoreKey, 0, len(rs.storesParams))
	for key := range rs.storesParams {
		storesKeys = append(storesKeys, key)
	}
	// deterministic iteration order for upgrades
	sort.Slice(storesKeys, func(i, j int) bool {
		return storesKeys[i].Name() < storesKeys[j].Name()
	})

	initialStores := make([]string, 0, len(storesKeys))
	for _, key := range storesKeys {
		if rs.storesParams[key].typ == types.StoreTypeIAVL {
			initialStores = append(initialStores, key.Name())
		}
	}

	opts := rs.opts
	opts.CreateIfMissing = true
	opts.InitialStores = initialStores
	opts.TargetVersion = uint32(version)
	// a previously loaded db holds the directory lock memiavl.Load needs.
	if err := rs.closeDBForReload(); err != nil {
		return fmt.Errorf("failed to close db: %w", err)
	}
	db, err := memiavl.Load(rs.dir, opts, rs.chainId)
	if err != nil {
		return errors.Wrapf(err, "fail to load memiavl at %s", rs.dir)
	}
	dbInstalled := false
	defer func() {
		if !dbInstalled {
			_ = db.Close()
		}
	}()

	var treeUpgrades []*memiavl.TreeNameUpgrade
	if upgrades != nil {
		if treeUpgrades, err = rs.memiavlTreeUpgrades(db, upgrades); err != nil {
			return err
		}
	}

	if len(treeUpgrades) > 0 {
		if err := db.ApplyUpgrades(treeUpgrades); err != nil {
			return err
		}
	}

	// Validate latest and post-upgrade membership. Historical loads may
	// legitimately contain stores that were deleted or renamed later.
	if version == 0 || len(treeUpgrades) > 0 {
		if err := validateMemiAVLTreeMembership(db, initialStores); err != nil {
			return err
		}
	}

	newStores := make(map[types.StoreKey]types.CommitStore, len(storesKeys))
	for _, key := range storesKeys {
		newStores[key], err = rs.loadCommitStoreFromParams(db, key, rs.storesParams[key])
		if err != nil {
			return err
		}
	}

	rs.db = db
	dbInstalled = true
	rs.stores = newStores
	rs.publishQuerySnapshot()

	return nil
}

// memiavlTreeUpgrades skips deletes of trees the node doesn't have and turns renames into adds when the old tree is absent both at load and at that point in the batch, as the SDK does.
func (rs *Store) memiavlTreeUpgrades(db *memiavl.DB, upgrades *types.StoreUpgrades) ([]*memiavl.TreeNameUpgrade, error) {
	trees := db.Trees()
	// Count trees per name as the batch goes: memiavl applies entries in order and allows duplicate names until the end.
	treeCounts := make(map[string]int, len(trees))
	for _, tree := range trees {
		treeCounts[tree.Name]++
	}

	var treeUpgrades []*memiavl.TreeNameUpgrade
	for _, name := range upgrades.Deleted {
		// This also collapses repeated deletes, which ApplyUpgrades rejects.
		if treeCounts[name] == 0 {
			rs.logger.Info("skip deleting memiavl tree the node doesn't have", "name", name)
			continue
		}
		treeCounts[name]--
		treeUpgrades = append(treeUpgrades, &memiavl.TreeNameUpgrade{Name: name, Delete: true})
	}
	for _, name := range upgrades.Added {
		treeCounts[name]++
		treeUpgrades = append(treeUpgrades, &memiavl.TreeNameUpgrade{Name: name})
	}
	for _, rename := range upgrades.Renamed {
		if treeCounts[rename.OldKey] == 0 {
			if db.TreeByName(rename.OldKey) != nil {
				// The SDK would copy the old tree's committed data, which an empty tree would silently diverge from.
				return nil, fmt.Errorf("rename from memiavl tree %s that an earlier upgrade entry already deleted or renamed", rename.OldKey)
			}
			// Warn because nodes that hold the old tree move its data, so their app hash can differ.
			rs.logger.Warn("add empty memiavl tree for a rename from a tree the node doesn't have", "old", rename.OldKey, "new", rename.NewKey)
			treeCounts[rename.NewKey]++
			treeUpgrades = append(treeUpgrades, &memiavl.TreeNameUpgrade{Name: rename.NewKey})
			continue
		}
		treeCounts[rename.OldKey]--
		treeCounts[rename.NewKey]++
		treeUpgrades = append(treeUpgrades, &memiavl.TreeNameUpgrade{Name: rename.NewKey, RenameFrom: rename.OldKey})
	}
	return treeUpgrades, nil
}

func validateMemiAVLTreeMembership(db *memiavl.DB, expectedNames []string) error {
	expected := make(map[string]struct{}, len(expectedNames))
	for _, name := range expectedNames {
		expected[name] = struct{}{}
	}

	unexpected := make([]string, 0)
	for _, tree := range db.Trees() {
		if _, ok := expected[tree.Name]; ok {
			delete(expected, tree.Name)
			continue
		}
		unexpected = append(unexpected, tree.Name)
	}

	missing := make([]string, 0, len(expected))
	for name := range expected {
		missing = append(missing, name)
	}

	if len(missing) > 0 || len(unexpected) > 0 {
		// The map iteration order is undefined, so sort missing for deterministic
		// error presentation. unexpected follows db.Trees(), which is ordered by name.
		sort.Strings(missing)
		return fmt.Errorf("memiavl tree membership mismatch: missing=%v unexpected=%v", missing, unexpected)
	}
	return nil
}

func (rs *Store) loadCommitStoreFromParams(db *memiavl.DB, key types.StoreKey, params storeParams) (types.CommitStore, error) {
	switch params.typ {
	case types.StoreTypeMulti:
		panic("recursive MultiStores not yet supported")
	case types.StoreTypeIAVL:
		tree := db.TreeByName(key.Name())
		if tree == nil {
			return nil, fmt.Errorf("new store is not added in upgrades: %s", key.Name())
		}
		return types.CommitStore(memiavlstore.New(tree, rs.logger)), nil
	case types.StoreTypeDB:
		panic("recursive MultiStores not yet supported")
	case types.StoreTypeTransient:
		if _, ok := key.(*types.TransientStoreKey); !ok {
			return nil, fmt.Errorf("unexpected key type for a TransientStoreKey; got: %s, %T", key.String(), key)
		}

		return transient.NewStore(), nil

	case types.StoreTypeMemory:
		if _, ok := key.(*types.MemoryStoreKey); !ok {
			return nil, fmt.Errorf("unexpected key type for a MemoryStoreKey; got: %s", key.String())
		}

		return mem.NewStore(), nil

	default:
		return rs.loadExtraStore(db, key, params)
	}
}

// LoadVersion Implements interface CommitMultiStore
// used by export cmd
func (rs *Store) LoadVersion(ver int64) error {
	return rs.LoadVersionAndUpgrade(ver, nil)
}

// SetInterBlockCache is a noop here because memiavl do caching on it's own, which works well with zero-copy.
func (rs *Store) SetInterBlockCache(c types.MultiStorePersistentCache) {}

// SetInitialVersion Implements interface CommitMultiStore
// used by InitChain when the initial height is bigger than 1
func (rs *Store) SetInitialVersion(version int64) error {
	if err := rs.db.SetInitialVersion(version); err != nil {
		return err
	}
	rs.publishQuerySnapshot()
	return nil
}

// SetIAVLCacheSize Implements interface CommitMultiStore
func (rs *Store) SetIAVLCacheSize(size int) {
}

// SetIAVLDisableFastNode Implements interface CommitMultiStore
func (rs *Store) SetIAVLDisableFastNode(disable bool) {
}

// SetIAVLSyncPruning Implements interface CommitMultiStore
func (rs *Store) SetIAVLSyncPruning(syncPruning bool) {
}

// SetLazyLoading Implements interface CommitMultiStore
func (rs *Store) SetLazyLoading(lazyLoading bool) {
}

func (rs *Store) SetMemIAVLOptions(opts memiavl.Options) {
	if opts.Logger == nil {
		opts.Logger = memiavl.Logger(rs.logger.With("module", "memiavl"))
	}
	rs.opts = opts
}

// RollbackToVersion delete the versions after `target` and update the latest version.
// it should only be called in standalone cli commands.
func (rs *Store) RollbackToVersion(target int64) error {
	if target <= 0 {
		return fmt.Errorf("invalid rollback height target: %d", target)
	}

	if target > math.MaxUint32 {
		return fmt.Errorf("rollback height target %d exceeds max uint32", target)
	}

	// the mounted stores stay; only the db and the history it held are replaced.
	if err := rs.closeDBAndHistory(); err != nil {
		return fmt.Errorf("failed to close db: %w", err)
	}

	opts := rs.opts
	opts.TargetVersion = uint32(target)
	opts.LoadForOverwriting = true

	var err error
	rs.db, err = memiavl.Load(rs.dir, opts, rs.chainId)
	if err != nil {
		// like a failed reload, don't leave stores over the closed trees.
		rs.stores = nil
		return err
	}
	for key, store := range rs.stores {
		if store.GetStoreType() != types.StoreTypeIAVL {
			continue
		}
		ms := store.(*memiavlstore.Store)
		// writes made before the rollback belong to a discarded height.
		ms.PopChangeSet()
		tree := rs.db.TreeByName(key.Name())
		if tree == nil {
			// an upgrade after the target added this store; it has no tree there.
			tree = memiavl.New(0)
		}
		ms.SetTree(tree)
	}
	rs.publishQuerySnapshot()

	return nil
}

// ListeningEnabled Implements interface CommitMultiStore
func (rs *Store) ListeningEnabled(key types.StoreKey) bool {
	if ls, ok := rs.listeners[key]; ok {
		return ls != nil
	}
	return false
}

// AddListeners Implements interface CommitMultiStore
func (rs *Store) AddListeners(keys []types.StoreKey) {
	for i := range keys {
		listener := rs.listeners[keys[i]]
		if listener == nil {
			rs.listeners[keys[i]] = types.NewMemoryListener()
		}
	}
}

// PopStateCache returns the accumulated state change messages from the CommitMultiStore
// Calling PopStateCache destroys only the currently accumulated state in each listener
// not the state in the store itself. This is a mutating and destructive operation.
// This method has been synchronized.
func (rs *Store) PopStateCache() []*types.StoreKVPair {
	var cache []*types.StoreKVPair
	for key := range rs.listeners {
		ls := rs.listeners[key]
		if ls != nil {
			cache = append(cache, ls.PopStateCache()...)
		}
	}
	sort.SliceStable(cache, func(i, j int) bool {
		return cache[i].StoreKey < cache[j].StoreKey
	})
	return cache
}

// GetStoreByName performs a lookup of a StoreKey given a store name typically
// provided in a path. The StoreKey is then used to perform a lookup and return
// a Store. If the Store is wrapped in an inter-block cache, it will be unwrapped
// prior to being returned. If the StoreKey does not exist, nil is returned.
func (rs *Store) GetStoreByName(name string) types.Store {
	key := rs.keysByName[name]
	if key == nil {
		return nil
	}

	return rs.GetCommitStore(key)
}

// Query Implements interface Queryable
func (rs *Store) Query(req *types.RequestQuery) (*types.ResponseQuery, error) {
	version := req.Height

	snap, _, err := rs.acquireForVersion(version)
	if err != nil {
		return nil, err
	}
	var db *memiavl.DB
	if snap != nil {
		defer rs.releaseQuerySnapshot(snap)
		db = snap.db
	} else {
		borrowedEntry, err := rs.borrowHistoricalDB(version)
		if err != nil {
			return nil, err
		}
		defer rs.historicalDBCache.release(borrowedEntry)
		db = borrowedEntry.db
	}

	path := req.Path
	storeName, subpath, err := parsePath(path)
	if err != nil {
		return nil, err
	}

	// db may be a historical snapshot whose store set differs from the
	// currently-mounted keysByName (e.g. stores deleted or renamed by a
	// later upgrade), so the snapshot's own tree set is authoritative.
	tree := db.TreeByName(storeName)
	if tree == nil {
		if _, ok := rs.keysByName[storeName]; !ok {
			return nil, errors.Wrapf(sdkerrors.ErrUnknownRequest, "no such store: %s", storeName)
		}
		return nil, errors.Wrapf(sdkerrors.ErrUnknownRequest, "store %s not present in historical snapshot at this version", storeName)
	}

	store := types.Queryable(memiavlstore.New(tree, rs.logger))

	// trim the path and make the query
	req.Path = subpath
	res, err := store.Query(req)
	if err != nil {
		return nil, err
	}

	if !req.Prove || !rootmulti.RequireProof(subpath) {
		return res, nil
	}

	if res.ProofOps == nil || len(res.ProofOps.Ops) == 0 {
		return nil, errors.Wrap(sdkerrors.ErrInvalidRequest, "proof is unexpectedly empty; ensure height has not been pruned")
	}

	// the published snapshot already holds its converted commit info.
	var commitInfo *types.CommitInfo
	if snap != nil {
		commitInfo = snap.lastCommitInfo
	} else {
		commitInfo = rs.commitInfoFromDB(db)
	}

	// Restore origin path and append proof op.
	res.ProofOps.Ops = append(res.ProofOps.Ops, commitInfo.ProofOp(storeName))

	return res, nil
}

// parsePath expects a format like /<storeName>[/<subpath>]
// Must start with /, subpath may be empty
// Returns error if it doesn't start with /
func parsePath(path string) (storeName, subpath string, err error) {
	if !strings.HasPrefix(path, "/") {
		return storeName, subpath, errors.Wrapf(sdkerrors.ErrUnknownRequest, "invalid path: %s", path)
	}

	paths := strings.SplitN(path[1:], "/", 2)
	storeName = paths[0]

	if len(paths) == 2 {
		subpath = "/" + paths[1]
	}

	return storeName, subpath, nil
}

type storeParams struct {
	key types.StoreKey
	typ types.StoreType
}

func newStoreParams(key types.StoreKey, typ types.StoreType) storeParams {
	return storeParams{
		key: key,
		typ: typ,
	}
}

func mergeStoreInfos(commitInfo *types.CommitInfo, storeInfos []types.StoreInfo) *types.CommitInfo {
	infos := make([]types.StoreInfo, 0, len(commitInfo.StoreInfos)+len(storeInfos))
	infos = append(infos, commitInfo.StoreInfos...)
	infos = append(infos, storeInfos...)
	sort.SliceStable(infos, func(i, j int) bool {
		return infos[i].Name < infos[j].Name
	})
	return &types.CommitInfo{
		Version:    commitInfo.Version,
		StoreInfos: infos,
	}
}

// amendCommitInfo add mem stores commit infos to keep it compatible with cosmos-sdk 0.46
func amendCommitInfo(commitInfo *types.CommitInfo, storeParams map[types.StoreKey]storeParams) *types.CommitInfo {
	var extraStoreInfos []types.StoreInfo
	for key := range storeParams {
		typ := storeParams[key].typ
		if typ != types.StoreTypeIAVL && typ != types.StoreTypeTransient {
			extraStoreInfos = append(extraStoreInfos, types.StoreInfo{
				Name:     key.Name(),
				CommitId: types.CommitID{},
			})
		}
	}
	return mergeStoreInfos(commitInfo, extraStoreInfos)
}

func convertCommitInfo(commitInfo *memiavl.CommitInfo) *types.CommitInfo {
	storeInfos := make([]types.StoreInfo, len(commitInfo.StoreInfos))
	for i, storeInfo := range commitInfo.StoreInfos {
		storeInfos[i] = types.StoreInfo{
			Name: storeInfo.Name,
			CommitId: types.CommitID{
				Version: storeInfo.CommitId.Version,
				Hash:    storeInfo.CommitId.Hash,
			},
		}
	}
	return &types.CommitInfo{
		Version:    commitInfo.Version,
		StoreInfos: storeInfos,
	}
}
