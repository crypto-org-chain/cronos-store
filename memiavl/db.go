package memiavl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alitto/pond"
	"github.com/tidwall/wal"
)

const (
	DefaultSnapshotInterval    = 1000
	LockFileName               = "LOCK"
	DefaultSnapshotWriterLimit = 4
	TmpSuffix                  = "-tmp"

	// the commit path polls under db.mtx; readers hold no lock.
	walPollInterval     = 50 * time.Nanosecond
	walReadPollInterval = time.Millisecond
	walCatchupTimeout   = 5 * time.Second
)

var (
	errReadOnly        = errors.New("db is read-only")
	errAsyncWriterQuit = errors.New("async wal writing goroutine quit unexpectedly")
	errSyncWALWrite    = errors.New("sync wal write failed")
)

// earliestIsGenesis is the earliestSnapshotCache marker for "the earliest
// kept snapshot is snapshot-0"; a real earliest version is always positive and
// zero means uncached.
const earliestIsGenesis = -1

// earliestCacheEntry keeps snapshot-0 distinct from the uncached zero.
func earliestCacheEntry(snapshotVersion int64) int64 {
	if snapshotVersion == 0 {
		return earliestIsGenesis
	}
	return snapshotVersion
}

// DB implements DB-like functionalities on top of MultiTree:
// - async snapshot rewriting
// - Write-ahead-log
//
// The memiavl.db directory looks like this:
// ```
// > current -> snapshot-N
// > snapshot-N
// >  bank
// >    kvs
// >    nodes
// >    metadata
// >  acc
// >  ... other stores
// > wal
// ```
type DB struct {
	MultiTree

	// previous MultiTree generation, retained for one reload cycle (see reloadMultiTree).
	retiredMultiTree *MultiTree

	dir      string
	logger   Logger
	fileLock FileLock
	readOnly bool

	// result channel of snapshot rewrite goroutine
	snapshotRewriteChan chan snapshotResult
	// context cancel function to cancel the snapshot rewrite goroutine
	snapshotRewriteCancel context.CancelFunc

	// the number of old snapshots to keep (excluding the latest one)
	snapshotKeepRecent uint32
	// block interval to take a new snapshot
	snapshotInterval uint32
	// make sure only one snapshot rewrite is running
	pruneSnapshotLock      sync.Mutex
	triggerStateSyncExport func(height int64)

	// invariant: the LastIndex always match the current version of MultiTree
	walReader   walReader
	walWriter   writeAheadLog // on a read-write DB, the same log as walReader; nil when read-only
	walChanSize int
	walChan     chan *walEntry
	walQuit     chan struct{} // closed when the async writer exits
	// latched wal write error; atomic so waiting readers see it without db.mtx.
	walErr atomic.Pointer[error]
	// a field so tests can shorten it.
	catchupTimeout time.Duration

	// pending changes, will be written into WAL in next Commit call
	pendingLog              WALEntry
	cachedPendingChangesets map[string]*NamedChangeSet

	// The assumptions to concurrency:
	// - The methods on DB are protected by a mutex
	// - Each call of Load loads a separate instance, in query scenarios,
	//   it should be immutable, the cache stores will handle the temporary writes.
	// - The DB for the state machine will handle writes through the Commit call,
	//   this method is the sole entry point for tree modifications, and there's no concurrency internally
	//   (the background snapshot rewrite is handled separately), so we don't need locks in the Tree.
	mtx sync.Mutex

	// max concurrent tree writers within one snapshot write.
	snapshotWriterLimit int

	// earliest retained snapshot version, filled lazily and refreshed by
	// pruneSnapshots; zero means not cached, earliestIsGenesis means snapshot-0.
	earliestSnapshotCache *atomic.Int64

	// reusable write batch
	wbatch wal.Batch
}

type Options struct {
	Logger          Logger
	CreateIfMissing bool
	InitialVersion  uint32
	ReadOnly        bool
	// the initial stores when initialize the empty instance
	InitialStores          []string
	SnapshotKeepRecent     uint32
	SnapshotInterval       uint32
	TriggerStateSyncExport func(height int64)
	// load the target version instead of latest version
	TargetVersion uint32
	// Buffer size for the asynchronous commit queue, -1 means synchronous commit,
	// default to 0.
	AsyncCommitBuffer int
	// ZeroCopy if true, the get and iterator methods could return a slice pointing to mmaped blob files.
	ZeroCopy bool
	// CacheSize defines the cache's max entry size for each memiavl store.
	CacheSize int
	// LoadForOverwriting if true rollbacks the state, specifically the Load method will
	// truncate the versions after the `TargetVersion`, the `TargetVersion` becomes the latest version.
	// it does nothing if the target version is `0`, and fails with wal.ErrOutOfRange if the target is outside the WAL.
	LoadForOverwriting bool

	// SnapshotWriterLimit caps concurrent tree writers within one snapshot write.
	SnapshotWriterLimit int
}

func (opts Options) Validate() error {
	if opts.ReadOnly && opts.CreateIfMissing {
		return errors.New("can't create db in read-only mode")
	}

	if opts.ReadOnly && opts.LoadForOverwriting {
		return errors.New("can't rollback db in read-only mode")
	}

	return nil
}

func (opts *Options) FillDefaults() {
	if opts.Logger == nil {
		opts.Logger = NewNopLogger()
	}

	if opts.SnapshotInterval == 0 {
		opts.SnapshotInterval = DefaultSnapshotInterval
	}

	if opts.SnapshotWriterLimit <= 0 {
		opts.SnapshotWriterLimit = DefaultSnapshotWriterLimit
	}
}

const (
	SnapshotPrefix = "snapshot-"
	SnapshotDirLen = len(SnapshotPrefix) + 20
)

func Load(dir string, opts Options, chainId string) (_ *DB, retErr error) {
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("invalid options: %w", err)
	}
	opts.FillDefaults()

	if opts.CreateIfMissing {
		if err := createDBIfNotExist(dir, opts.InitialVersion, chainId); err != nil {
			return nil, fmt.Errorf("fail to load db: %w", err)
		}
	}

	var (
		err      error
		fileLock FileLock
		mtree    *MultiTree
		reader   walReader
		writer   writeAheadLog
	)
	// until the DB takes ownership, an early return would leak the lock, the
	// snapshot's mmaps and the WAL, and a retried Load could never re-lock the dir.
	ownershipMoved := false
	defer func() {
		if ownershipMoved {
			return
		}
		if mtree != nil {
			retErr = errors.Join(retErr, mtree.Close())
		}
		if reader != nil {
			retErr = errors.Join(retErr, reader.Close())
		}
		if fileLock != nil {
			retErr = errors.Join(retErr, fileLock.Unlock(), fileLock.Destroy())
		}
	}()
	if !opts.ReadOnly {
		fileLock, err = LockFile(filepath.Join(dir, LockFileName))
		if err != nil {
			return nil, fmt.Errorf("fail to lock db: %w", err)
		}

		// cleanup any temporary directories left by interrupted snapshot rewrite
		if err := removeTmpDirs(dir); err != nil {
			return nil, fmt.Errorf("fail to cleanup tmp directories: %w", err)
		}
		// under the lock, a leftover tmp link is from a crash and would block every later link update.
		if err := os.Remove(currentTmpPath(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("fail to cleanup tmp current link: %w", err)
		}
	}

	snapshot := "current"
	if opts.TargetVersion > 0 {
		// find the biggest snapshot version that's less than or equal to the target version
		snapshotVersion, err := seekSnapshot(dir, opts.TargetVersion)
		if err != nil {
			return nil, fmt.Errorf("fail to seek snapshot: %w", err)
		}
		snapshot = snapshotName(snapshotVersion)
	}

	path := filepath.Join(dir, snapshot)
	mtree, err = LoadMultiTree(path, opts.ZeroCopy, opts.CacheSize, chainId)
	if errors.Is(err, errMissingCommitInfo) && fileLock != nil && opts.CreateIfMissing && opts.TargetVersion == 0 {
		mtree, err = recoverTornGenesis(dir, opts, chainId, err)
	}
	if err != nil {
		return nil, err
	}

	if opts.ReadOnly {
		// a live writer may own the WAL, so it must not be repaired from here.
		var readOnly *readOnlyWAL
		if readOnly, err = openReadOnlyWAL(walPath(dir)); err == nil {
			reader = readOnly
		}
	} else {
		var writable *wal.Log
		if writable, err = OpenWAL(walPath(dir), &wal.Options{NoCopy: true, NoSync: true}); err == nil {
			reader, writer = writable, writable
		}
	}
	if err != nil {
		return nil, err
	}

	rollback := opts.LoadForOverwriting && opts.TargetVersion > 0
	var targetIndex uint64
	if rollback {
		// writer is set: Validate rejects LoadForOverwriting with ReadOnly.
		targetIndex = walIndex(int64(opts.TargetVersion), mtree.initialVersion)
		firstIndex, err := writer.FirstIndex()
		if err != nil {
			return nil, fmt.Errorf("fail to read wal first index: %w", err)
		}
		lastIndex, err := writer.LastIndex()
		if err != nil {
			return nil, fmt.Errorf("fail to read wal last index: %w", err)
		}
		if targetIndex == 0 || targetIndex < firstIndex || targetIndex > lastIndex {
			return nil, fmt.Errorf("rollback target version %d is outside the wal: %w", opts.TargetVersion, wal.ErrOutOfRange)
		}
	}

	if opts.TargetVersion == 0 || int64(opts.TargetVersion) > mtree.Version() {
		if err := mtree.catchupWAL(reader, int64(opts.TargetVersion)); err != nil {
			return nil, err
		}
	}

	if rollback {
		currentSnapshot, err := os.Readlink(currentPath(dir))
		if err != nil {
			return nil, fmt.Errorf("fail to read current version: %w", err)
		}

		if snapshot != currentSnapshot {
			// move the link first: current may point at a snapshot deleted below.
			opts.Logger.Info("downgrade current link to", "snapshot", snapshot)
			if err := updateCurrentSymlink(dir, snapshot); err != nil {
				return nil, fmt.Errorf("fail to update current snapshot link: %w", err)
			}
		}

		// delete newer snapshots before the WAL cut, so no snapshot is ever newer than the WAL.
		if err := traverseSnapshots(dir, false, func(version int64) (bool, error) {
			if version <= int64(opts.TargetVersion) {
				return true, nil
			}

			if err := atomicRemoveDir(filepath.Join(dir, snapshotName(version))); err != nil {
				return true, fmt.Errorf("version %d: %w", version, err)
			}
			opts.Logger.Info("prune snapshot", "version", version)
			return false, nil
		}); err != nil {
			return nil, fmt.Errorf("fail to prune snapshots: %w", err)
		}
		// persist the deletions before the cut, so a power loss can't bring a snapshot back.
		if err := fsyncDir(dir); err != nil {
			return nil, fmt.Errorf("fail to sync snapshot deletions: %w", err)
		}

		opts.Logger.Info("truncate WAL from back", "version", opts.TargetVersion)
		if err := writer.TruncateBack(targetIndex); err != nil {
			return nil, fmt.Errorf("fail to truncate wal logs: %w", err)
		}
	}
	db := &DB{
		MultiTree:              *mtree,
		logger:                 opts.Logger,
		dir:                    dir,
		fileLock:               fileLock,
		readOnly:               opts.ReadOnly,
		walReader:              reader,
		walWriter:              writer,
		catchupTimeout:         walCatchupTimeout,
		walChanSize:            opts.AsyncCommitBuffer,
		snapshotKeepRecent:     opts.SnapshotKeepRecent,
		snapshotInterval:       opts.SnapshotInterval,
		triggerStateSyncExport: opts.TriggerStateSyncExport,
		snapshotWriterLimit:    opts.SnapshotWriterLimit,
		earliestSnapshotCache:  new(atomic.Int64),
	}
	ownershipMoved = true
	db.attachTraverseStateChanges()

	if !db.readOnly && db.Version() == 0 && len(opts.InitialStores) > 0 {
		// do the initial upgrade with the `opts.InitialStores`
		var upgrades []*TreeNameUpgrade
		for _, name := range opts.InitialStores {
			upgrades = append(upgrades, &TreeNameUpgrade{Name: name})
		}
		if err := db.ApplyUpgrades(upgrades); err != nil {
			// the DB owns the lock, tree and WAL now, so Close releases them.
			return nil, errors.Join(err, db.Close())
		}
	}

	return db, nil
}

func removeTmpDirs(rootDir string) error {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasSuffix(entry.Name(), TmpSuffix) {
			continue
		}

		if err := os.RemoveAll(filepath.Join(rootDir, entry.Name())); err != nil {
			return err
		}
	}

	return nil
}

// ReadOnly returns whether the DB is opened in read-only mode.
func (db *DB) ReadOnly() bool {
	return db.readOnly
}

// SetInitialVersion wraps `MultiTree.SetInitialVersion`.
// it do an immediate snapshot rewrite, because we can't use wal log to record this change,
// because we need it to convert versions to wal index in the first place.
func (db *DB) SetInitialVersion(initialVersion int64) error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		return errReadOnly
	}

	if db.lastCommitInfo.Version > 0 {
		return errors.New("initial version can only be set before any commit")
	}

	if err := db.MultiTree.SetInitialVersion(initialVersion); err != nil {
		return err
	}

	return initEmptyDB(db.dir, db.initialVersion, db.chainId)
}

// ApplyUpgrades wraps MultiTree.ApplyUpgrades, it also append the upgrades in a pending log,
// which will be persisted to the WAL in next Commit call.
func (db *DB) ApplyUpgrades(upgrades []*TreeNameUpgrade) error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		return errReadOnly
	}

	if err := db.MultiTree.ApplyUpgrades(upgrades); err != nil {
		return err
	}

	db.pendingLog.Upgrades = append(db.pendingLog.Upgrades, upgrades...)
	db.attachTraverseStateChanges()
	return nil
}

// ApplyChangeSets wraps MultiTree.ApplyChangeSets, it also append the changesets in the pending log,
// which will be persisted to the WAL in next Commit call.
func (db *DB) ApplyChangeSets(changeSets []*NamedChangeSet) error {
	if len(changeSets) == 0 {
		return nil
	}

	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		return errReadOnly
	}

	if len(db.pendingLog.Changesets) == 0 {
		db.setPendingChangeSets(changeSets)
		return db.MultiTree.ApplyChangeSets(changeSets)
	}

	// slow path, merge into exist changesets one store at a time,
	// should not happen in normal state machine life-cycle.
	for _, cs := range changeSets {
		if err := db.applyChangeSet(cs.Name, cs.Changeset); err != nil {
			return err
		}
	}
	return nil
}

// ApplyChangeSet wraps MultiTree.ApplyChangeSet, it also append the changesets in the pending log,
// which will be persisted to the WAL in next Commit call.
func (db *DB) ApplyChangeSet(name string, changeSet ChangeSet) error {
	if len(changeSet.Pairs) == 0 {
		return nil
	}

	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.applyChangeSet(name, changeSet)
}

func (db *DB) applyChangeSet(name string, changeSet ChangeSet) error {
	if len(changeSet.Pairs) == 0 {
		return nil
	}

	if db.readOnly {
		return errReadOnly
	}

	db.ensurePendingChangesetMap()
	if existing, ok := db.cachedPendingChangesets[name]; ok {
		existing.Changeset.Pairs = append(existing.Changeset.Pairs, changeSet.Pairs...)
	} else {
		db.insertPendingChangeSet(&NamedChangeSet{Name: name, Changeset: changeSet})
	}

	return db.MultiTree.ApplyChangeSet(name, changeSet)
}

func (db *DB) setPendingChangeSets(changeSets []*NamedChangeSet) {
	db.pendingLog.Changesets = changeSets
	if len(changeSets) == 0 {
		db.clearPendingChangesetMap()
		return
	}

	db.rebuildPendingChangesetMap(changeSets)
}

func (db *DB) ensurePendingChangesetMap() {
	if len(db.pendingLog.Changesets) == 0 {
		db.clearPendingChangesetMap()
		return
	}

	if db.cachedPendingChangesets != nil {
		return
	}

	db.rebuildPendingChangesetMap(db.pendingLog.Changesets)
}

func (db *DB) clearPendingChangesetMap() {
	if db.cachedPendingChangesets != nil {
		clear(db.cachedPendingChangesets)
	}
}

func (db *DB) rebuildPendingChangesetMap(changeSets []*NamedChangeSet) {
	m := db.cachedPendingChangesets
	if m == nil {
		m = make(map[string]*NamedChangeSet, len(changeSets))
	} else {
		clear(m)
	}
	for _, cs := range changeSets {
		if cs != nil {
			m[cs.Name] = cs
		}
	}
	db.cachedPendingChangesets = m
}

func (db *DB) insertPendingChangeSet(cs *NamedChangeSet) {
	if db.cachedPendingChangesets == nil {
		db.cachedPendingChangesets = make(map[string]*NamedChangeSet)
	}
	db.cachedPendingChangesets[cs.Name] = cs

	oldLen := len(db.pendingLog.Changesets)
	if oldLen == 0 || db.pendingLog.Changesets[oldLen-1].Name < cs.Name {
		db.pendingLog.Changesets = append(db.pendingLog.Changesets, cs)
		return
	}

	idx := sort.Search(oldLen, func(i int) bool {
		return db.pendingLog.Changesets[i].Name >= cs.Name
	})
	db.pendingLog.Changesets = append(db.pendingLog.Changesets, nil)
	if idx < oldLen {
		copy(db.pendingLog.Changesets[idx+1:], db.pendingLog.Changesets[idx:oldLen])
	}
	db.pendingLog.Changesets[idx] = cs
}

// checkAsyncTasks checks the status of background tasks non-blocking-ly and process the result
func (db *DB) checkAsyncTasks() error {
	return errors.Join(
		db.walError(),
		db.checkBackgroundSnapshotRewrite(),
	)
}

func (db *DB) latchWalErr(err error) {
	if err != nil {
		db.walErr.CompareAndSwap(nil, &err)
	}
}

func (db *DB) walError() error {
	if err := db.walErr.Load(); err != nil {
		return *err
	}
	return nil
}

// CommittedVersion returns the latest version written in wal, or snapshot version if wal is empty.
func (db *DB) CommittedVersion() (int64, error) {
	if db.walReader == nil {
		return 0, wal.ErrClosed
	}
	lastIndex, err := db.walReader.LastIndex()
	if err != nil {
		return 0, err
	}
	return committedVersionAt(lastIndex, db.initialVersion, db.SnapshotVersion()), nil
}

// committedVersionAt falls back to the snapshot version only while the wal is empty: a reload can
// put the snapshot ahead of a non-empty wal.
func committedVersionAt(lastIndex uint64, initialVersion uint32, snapshotVersion int64) int64 {
	if lastIndex == 0 {
		return snapshotVersion
	}
	return walVersion(lastIndex, initialVersion)
}

// waitCommittedVersion requires db.mtx; the async writer never takes it.
func (db *DB) waitCommittedVersion(targetVersion int64) error {
	target, err := db.walTargetLocked(targetVersion)
	if err != nil {
		return err
	}
	return db.waitForWAL(target, walPollInterval)
}

// checkBackgroundSnapshotRewrite check the result of background snapshot rewrite, cleans up the old snapshots and switches to a new multitree
func (db *DB) checkBackgroundSnapshotRewrite() error {
	// check the completeness of background snapshot rewriting
	select {
	case result := <-db.snapshotRewriteChan:
		db.snapshotRewriteChan = nil
		db.snapshotRewriteCancel = nil

		if result.mtree == nil {
			if result.err != nil {
				// background snapshot rewrite failed
				return fmt.Errorf("background snapshot rewriting failed: %w", result.err)
			}

			// background snapshot rewrite don't success, but no error to propagate, ignore it.
			return nil
		}

		// wait for potential pending wal writings to finish, to make sure we catch up to latest state.
		// in real world, block execution should be slower than wal writing, so this should not block for long.
		if err := db.waitCommittedVersion(db.lastCommitInfo.Version); err != nil {
			return errors.Join(err, result.mtree.Close())
		}

		// catchup the remaining wal
		if err := result.mtree.catchupWAL(db.walReader, 0); err != nil {
			return errors.Join(fmt.Errorf("final catchup failed: %w", err), result.mtree.Close())
		}

		// do the switch
		if err := db.reloadMultiTree(result.mtree); err != nil {
			return fmt.Errorf("switch multitree failed: %w", err)
		}
		db.logger.Info("switched to new snapshot", "version", db.MultiTree.Version())

		db.pruneSnapshots()

		// trigger state-sync snapshot export
		if db.triggerStateSyncExport != nil {
			db.triggerStateSyncExport(db.SnapshotVersion())
		}
	default:
	}

	return nil
}

// pruneSnapshots prune the old snapshots
func (db *DB) pruneSnapshots() {
	// wait until last prune finish
	db.pruneSnapshotLock.Lock()

	initialVersion := db.initialVersion
	wal := db.walWriter
	if wal == nil {
		db.pruneSnapshotLock.Unlock()
		return
	}

	go func() {
		defer db.pruneSnapshotLock.Unlock()

		currentVersion, err := currentVersion(db.dir)
		if err != nil {
			db.logger.Error("failed to read current snapshot version", "err", err)
			return
		}

		counter := db.snapshotKeepRecent
		earliestKept := currentVersion
		var pruned []int64
		if err := traverseSnapshots(db.dir, false, func(version int64) (bool, error) {
			if version >= currentVersion {
				// ignore any newer snapshot directories, there could be ongoning snapshot rewrite.
				return false, nil
			}

			if counter > 0 {
				counter--
				earliestKept = version
				return false, nil
			}

			pruned = append(pruned, version)
			return false, nil
		}); err != nil {
			db.logger.Error("fail to prune snapshots", "err", err)
			return
		}

		if len(pruned) > 0 {
			// advance before deleting, so readers reject these heights instead of failing to load them.
			db.earliestSnapshotCache.Store(earliestCacheEntry(earliestKept))
		}
		for _, version := range pruned {
			name := snapshotName(version)
			db.logger.Info("prune snapshot", "name", name)

			if err := atomicRemoveDir(filepath.Join(db.dir, name)); err != nil {
				db.logger.Error("failed to prune snapshot", "err", err)
			}
		}

		// truncate WAL until the earliest remaining snapshot
		earliestVersion, err := firstSnapshotVersion(db.dir)
		if err != nil {
			// The snapshots are already deleted, so a cached version may name one of
			// them. Invalidate to force readers back to a directory scan.
			db.earliestSnapshotCache.Store(0)
			db.logger.Error("failed to find first snapshot", "err", err)
			return
		}
		db.earliestSnapshotCache.Store(earliestCacheEntry(earliestVersion))

		// guard against walIndex underflow: when earliestVersion < initialVersion-1,
		// the genesis placeholder snapshot has no corresponding wal entries yet.
		if earliestVersion+1 < int64(initialVersion) {
			return
		}

		if err := wal.TruncateFront(walIndex(earliestVersion+1, initialVersion)); err != nil {
			db.logger.Error("failed to truncate wal", "err", err, "version", earliestVersion+1)
		}
	}()
}

// Commit wraps SaveVersion to bump the version and writes the pending changes into log files to persist on disk
func (db *DB) Commit() (int64, error) {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		return 0, errReadOnly
	}

	if err := db.walError(); err != nil {
		return 0, err
	}

	v, err := db.MultiTree.SaveVersion(true)
	if err != nil {
		return 0, err
	}

	// write logs if enabled
	if db.walWriter != nil {
		entry := walEntry{index: walIndex(v, db.initialVersion), data: db.pendingLog}
		if db.walChanSize >= 0 {
			if db.walChan == nil {
				db.initAsyncCommit()
			}

			// watch walQuit so a dead writer surfaces its error instead of
			// blocking the send forever under db.mtx.
			select {
			case db.walChan <- &entry:
			case <-db.walQuit:
				db.latchWalErr(errAsyncWriterQuit) // defensive: the writer latches before closing walQuit
				return 0, db.walError()
			}
		} else if err := db.writeWALSync(&entry); err != nil {
			// latched like an async writer death: commit info is already ahead of the wal.
			db.latchWalErr(fmt.Errorf("%w: %w", errSyncWALWrite, err))
			return 0, db.walError()
		}
	}

	db.pendingLog = WALEntry{}
	if db.cachedPendingChangesets != nil {
		clear(db.cachedPendingChangesets)
	}

	if err := db.checkAsyncTasks(); err != nil {
		return 0, err
	}
	db.rewriteIfApplicable(v)

	return v, nil
}

func (db *DB) writeWALSync(entry *walEntry) error {
	lastIndex, err := db.walWriter.LastIndex()
	if err != nil {
		return err
	}

	db.wbatch.Clear()
	if err := writeEntry(&db.wbatch, db.logger, lastIndex, entry); err != nil {
		return err
	}
	return db.walWriter.WriteBatch(&db.wbatch)
}

func (db *DB) initAsyncCommit() {
	walChan := make(chan *walEntry, db.walChanSize)
	walQuit := make(chan struct{})

	go func() {
		defer close(walQuit)
		if err := db.writeWALAsync(walChan); err != nil {
			db.latchWalErr(fmt.Errorf("%w: %w", errAsyncWriterQuit, err))
		}
	}()

	db.walChan = walChan
	db.walQuit = walQuit
}

func (db *DB) writeWALAsync(walChan <-chan *walEntry) error {
	batch := wal.Batch{}
	for {
		entries := channelBatchRecv(walChan)
		if len(entries) == 0 {
			// channel is closed
			return nil
		}

		lastIndex, err := db.walWriter.LastIndex()
		if err != nil {
			return err
		}

		for _, entry := range entries {
			if err := writeEntry(&batch, db.logger, lastIndex, entry); err != nil {
				return err
			}
		}

		if err := db.walWriter.WriteBatch(&batch); err != nil {
			return err
		}
		batch.Clear()
	}
}

// WaitAsyncCommit waits for the completion of async commit and returns any latched wal write error.
func (db *DB) WaitAsyncCommit() error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.waitAsyncCommit()
}

func (db *DB) waitAsyncCommit() error {
	if db.walChan == nil {
		return db.walError()
	}

	close(db.walChan)
	<-db.walQuit

	db.walChan = nil
	db.walQuit = nil
	return db.walError()
}

// Copy returns a read-only view of the current state that shares the live
// snapshot's mmap. It stays valid across reloads; Close it when done.
func (db *DB) Copy() *DB {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.readOnlyCopy(db.cacheSize)
}

// CopyWithCacheSize is Copy with an explicit node cache size. Pass 0 for a
// short-lived copy: its cache would start cold and never pay for itself.
func (db *DB) CopyWithCacheSize(cacheSize int) *DB {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.readOnlyCopy(cacheSize)
}

// A copy has no WAL and shares the source's directory, so writes through it
// would be lost or would rewrite the source's snapshots.
func (db *DB) readOnlyCopy(cacheSize int) *DB {
	cloned := db.copy(cacheSize)
	cloned.readOnly = true
	return cloned
}

func (db *DB) copy(cacheSize int) *DB {
	mtree := db.MultiTree.Copy(cacheSize)

	cloned := &DB{
		MultiTree:           *mtree,
		logger:              db.logger,
		dir:                 db.dir,
		snapshotWriterLimit: db.snapshotWriterLimit,
	}
	// shared so a prune after this copy is taken still reaches its readers.
	cloned.earliestSnapshotCache = db.earliestSnapshotCache
	cloned.attachTraverseStateChanges()
	return cloned
}

// RewriteSnapshot writes the current version of memiavl into a snapshot, and update the `current` symlink.
func (db *DB) RewriteSnapshot() error {
	return db.RewriteSnapshotWithContext(context.Background())
}

// RewriteSnapshotWithContext writes the current version of memiavl into a snapshot, and update the `current` symlink.
func (db *DB) RewriteSnapshotWithContext(ctx context.Context) error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		return errReadOnly
	}

	snapshotDir := snapshotName(db.lastCommitInfo.Version)
	tmpDir := snapshotDir + TmpSuffix
	path := filepath.Join(db.dir, tmpDir)
	if err := writeSnapshotWithLimit(ctx, &db.MultiTree, path, db.snapshotWriterLimit); err != nil {
		return errors.Join(err, os.RemoveAll(path))
	}
	if err := os.Rename(path, filepath.Join(db.dir, snapshotDir)); err != nil {
		return err
	}
	if err := fsyncDir(db.dir); err != nil {
		return err
	}
	return updateCurrentSymlink(db.dir, snapshotDir)
}

func (db *DB) Reload() error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.reload()
}

func (db *DB) reload() error {
	mtree, err := LoadMultiTree(currentPath(db.dir), db.zeroCopy, db.cacheSize, db.chainId)
	if err != nil {
		return err
	}
	return db.reloadMultiTree(mtree)
}

func (db *DB) reloadMultiTree(mtree *MultiTree) error {
	// do the fallible work first; on failure the new tree isn't installed, so
	// close it to release its mmap'd snapshot.
	if err := mtree.applyWALEntry(db.pendingLog); err != nil {
		return errors.Join(err, mtree.Close())
	}
	if db.retiredMultiTree != nil {
		if err := db.retiredMultiTree.Close(); err != nil {
			db.retiredMultiTree = nil // closed (even if partially); don't close again
			return errors.Join(err, mtree.Close())
		}
	}

	// retain the outgoing generation for one reload cycle: readers of the live
	// trees may still hold PersistedNodes into its mmap'd snapshot. Copies hold
	// their own reference.
	old := db.MultiTree
	db.MultiTree = *mtree
	db.retiredMultiTree = &old
	db.attachTraverseStateChanges()
	return nil
}

// rewriteIfApplicable execute the snapshot rewrite strategy according to current height
func (db *DB) rewriteIfApplicable(height int64) {
	if height%int64(db.snapshotInterval) != 0 {
		return
	}

	if err := db.rewriteSnapshotBackground(); err != nil {
		db.logger.Error("failed to rewrite snapshot in background", "err", err)
	}
}

type snapshotResult struct {
	mtree *MultiTree
	err   error
}

// RewriteSnapshotBackground rewrite snapshot in a background goroutine,
// `Commit` will check the complete status, and switch to the new snapshot.
func (db *DB) RewriteSnapshotBackground() error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		return errReadOnly
	}

	return db.rewriteSnapshotBackground()
}

func (db *DB) rewriteSnapshotBackground() error {
	if db.snapshotRewriteChan != nil {
		return errors.New("there's another ongoing snapshot rewriting process")
	}

	ctx, cancel := context.WithCancel(context.Background())

	ch := make(chan snapshotResult)
	db.snapshotRewriteChan = ch
	db.snapshotRewriteCancel = cancel

	cloned := db.copy(0)
	wal := db.walReader
	logger, dir, version := db.logger, db.dir, cloned.Version()
	zeroCopy, cacheSize, chainID := db.zeroCopy, db.cacheSize, db.chainId
	go func() {
		defer close(ch)

		logger.Info("start rewriting snapshot", "version", version)
		err := cloned.RewriteSnapshotWithContext(ctx)
		// release the clone before handing back a result, so the generation it pins
		// can be unmapped once the DB drops it.
		if cerr := cloned.Close(); cerr != nil {
			logger.Error("failed to release snapshot rewrite copy", "err", cerr)
		}
		if err != nil {
			// write error log but don't stop the client, it could happen when load an old version.
			logger.Error("failed to rewrite snapshot", "err", err)
			return
		}
		logger.Info("finished rewriting snapshot", "version", version)
		mtree, err := LoadMultiTree(currentPath(dir), zeroCopy, cacheSize, chainID)
		if err != nil {
			ch <- snapshotResult{err: err}
			return
		}

		// do a best effort catch-up, will do another final catch-up in main thread.
		if err := mtree.catchupWAL(wal, 0); err != nil {
			ch <- snapshotResult{err: errors.Join(err, mtree.Close())}
			return
		}

		logger.Info("finished best-effort WAL catchup", "version", version, "latest", mtree.Version())

		ch <- snapshotResult{mtree: mtree}
	}()

	return nil
}

// Close also reports a latched wal write error.
func (db *DB) Close() error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	errs := []error{db.waitAsyncCommit()}

	if db.snapshotRewriteChan != nil {
		db.snapshotRewriteCancel()
		// cancel can't stop a rewrite that already finished, so release the tree it loaded.
		if result := <-db.snapshotRewriteChan; result.mtree != nil {
			errs = append(errs, result.mtree.Close())
		}
		db.snapshotRewriteChan = nil
		db.snapshotRewriteCancel = nil
	}

	// wait for any in-flight prune goroutine to finish before closing the WAL.
	db.pruneSnapshotLock.Lock()
	defer db.pruneSnapshotLock.Unlock()

	errs = append(errs, db.MultiTree.Close())

	// copies have no wal, and a previous Close nils it.
	if db.walReader != nil {
		errs = append(errs, db.walReader.Close())
	}
	db.walReader = nil
	db.walWriter = nil

	if db.retiredMultiTree != nil {
		errs = append(errs, db.retiredMultiTree.Close())
		db.retiredMultiTree = nil
	}

	if db.fileLock != nil {
		errs = append(errs, db.fileLock.Unlock(), db.fileLock.Destroy())
		db.fileLock = nil
	}

	return errors.Join(errs...)
}

// TreeByName wraps MultiTree.TreeByName to add a lock.
func (db *DB) TreeByName(name string) *Tree {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.MultiTree.TreeByName(name)
}

// Version wraps MultiTree.Version to add a lock.
func (db *DB) Version() int64 {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.MultiTree.Version()
}

// LastCommitInfo returns the last commit info.
func (db *DB) LastCommitInfo() *CommitInfo {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.MultiTree.LastCommitInfo()
}

func (db *DB) SaveVersion(updateCommitInfo bool) (int64, error) {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		return 0, errReadOnly
	}

	return db.MultiTree.SaveVersion(updateCommitInfo)
}

func (db *DB) WorkingCommitInfo() *CommitInfo {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return db.MultiTree.WorkingCommitInfo()
}

// FirstVersion returns the earliest version that still has WAL entries on disk.
func (db *DB) FirstVersion() (int64, error) {
	db.mtx.Lock()
	walLog, initialVersion, err := db.walReaderLocked()
	db.mtx.Unlock()
	if err != nil {
		return 0, err
	}

	firstIndex, err := walLog.FirstIndex()
	if err != nil {
		return 0, err
	}
	if firstIndex == 0 {
		return 0, nil
	}
	return walVersion(firstIndex, initialVersion), nil
}

// EarliestVersion returns the earliest queryable version, which is the
// version of the earliest snapshot retained on disk. WAL entries older than
// the earliest snapshot are pruned, so the snapshot version is the true
// lower bound for queries.
//
// The node Status endpoint calls this per request, so the earliest snapshot
// version is cached and refreshed by pruneSnapshots instead of scanning the
// snapshot directory. While snapshot-0 is the earliest one kept,
// the result is initialVersion, read under db.mtx since SetInitialVersion and
// Reload can still change it.
func (db *DB) EarliestVersion() (int64, error) {
	v := db.earliestSnapshotCache.Load()
	if v == 0 {
		snapshotVersion, err := firstSnapshotVersion(db.dir)
		if err != nil {
			return 0, err
		}
		// cache the marker, not the fallback; pruneSnapshots replaces it once snapshot-0 is gone.
		v = earliestCacheEntry(snapshotVersion)
		db.cacheEarliestVersion(v)
	}
	if v > 0 {
		return v, nil
	}
	// snapshot-0 is the genesis placeholder; the first queryable height is
	// initialVersion (defaults to 1 for standard chains).
	db.mtx.Lock()
	v = int64(db.initialVersion)
	db.mtx.Unlock()
	if v == 0 {
		v = 1
	}
	return v, nil
}

// cacheEarliestVersion fills only an empty cache, so a scan that raced a prune
// can't overwrite the prune's newer value.
func (db *DB) cacheEarliestVersion(v int64) {
	db.earliestSnapshotCache.CompareAndSwap(0, v)
}

// FirstStoreVersions returns the first version each store appears in the WAL.
// Fails if the wal stalls longer than the catch-up timeout or a wal write failed.
func (db *DB) FirstStoreVersions(stores []string) (map[string]int64, error) {
	result := make(map[string]int64, len(stores))
	if len(stores) == 0 {
		if err := db.walError(); err != nil {
			return nil, err
		}
		return result, nil
	}

	walLog, initialVersion, err := db.waitWALForRead(0, true /* wait */)
	if err != nil {
		return nil, err
	}

	firstIndex, err := walLog.FirstIndex()
	if err != nil {
		return nil, err
	}
	lastIndex, err := walLog.LastIndex()
	if err != nil {
		return nil, err
	}
	if firstIndex == 0 || lastIndex == 0 {
		return result, nil
	}

	targets := make(map[string]struct{}, len(stores))
	for _, store := range stores {
		if _, ok := targets[store]; !ok {
			targets[store] = struct{}{}
		}
	}

	for idx := firstIndex; idx <= lastIndex; idx++ {
		if len(result) == len(targets) {
			break
		}

		data, err := walLog.Read(idx)
		if err != nil {
			return nil, err
		}
		var entry WALEntry
		if err := entry.Unmarshal(data); err != nil {
			return nil, err
		}
		version := walVersion(idx, initialVersion)
		for _, changeset := range entry.Changesets {
			if _, ok := targets[changeset.Name]; !ok {
				continue
			}
			if _, recorded := result[changeset.Name]; recorded {
				continue
			}
			result[changeset.Name] = version
		}
	}

	return result, nil
}

// waitWALForRead waits for lastCommitInfo, or only upTo when it's positive and lower.
func (db *DB) waitWALForRead(upTo int64, wait bool) (walReader, uint32, error) {
	db.mtx.Lock()
	version := db.lastCommitInfo.Version
	switch {
	// a read-only wal never advances, so waiting can only time out.
	case !wait || db.readOnly:
		version = 0
	case upTo > 0 && upTo < version:
		version = upTo
	}
	target, err := db.walTargetLocked(version)
	db.mtx.Unlock()
	if err != nil {
		return nil, 0, err
	}
	return target.log, target.initialVersion, db.waitForWAL(target, walReadPollInterval)
}

type walTarget struct {
	log             walReader
	initialVersion  uint32
	version         int64
	snapshotVersion int64
}

func (db *DB) walReaderLocked() (walReader, uint32, error) {
	if db.walReader == nil {
		return nil, 0, errors.New("wal is not initialized")
	}
	return db.walReader, db.initialVersion, nil
}

func (db *DB) walTargetLocked(version int64) (walTarget, error) {
	walLog, initialVersion, err := db.walReaderLocked()
	if err != nil {
		return walTarget{}, err
	}
	return walTarget{
		log:             walLog,
		initialVersion:  initialVersion,
		version:         version,
		snapshotVersion: db.SnapshotVersion(),
	}, nil
}

// a latched wal error wins even when the wal looks caught up. The timeout restarts on progress,
// but can't bound a write hung inside wal.Log, whose lock LastIndex shares.
func (db *DB) waitForWAL(t walTarget, pollInterval time.Duration) error {
	// no wal entry exists below initialVersion.
	if t.version < int64(t.initialVersion) || t.version <= 0 {
		return db.walError()
	}

	deadline := time.Now().Add(db.catchupTimeout)
	var seenIndex uint64
	for {
		if err := db.walError(); err != nil {
			return err
		}
		lastIndex, err := t.log.LastIndex()
		if err != nil {
			return fmt.Errorf("get wal version failed: %w", err)
		}
		current := committedVersionAt(lastIndex, t.initialVersion, t.snapshotVersion)
		if current >= t.version {
			return nil
		}
		if lastIndex > seenIndex {
			seenIndex = lastIndex
			deadline = time.Now().Add(db.catchupTimeout)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for wal to catch up to version %d, current: %d", t.version, current)
		}
		time.Sleep(pollInterval)
	}
}

// UpdateCommitInfo wraps MultiTree.UpdateCommitInfo to add a lock.
func (db *DB) UpdateCommitInfo() {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	if db.readOnly {
		panic("can't update commit info in read-only mode")
	}

	db.MultiTree.UpdateCommitInfo()
}

// WriteSnapshot wraps MultiTree.WriteSnapshot to add a lock.
func (db *DB) WriteSnapshot(dir string) error {
	return db.WriteSnapshotWithContext(context.Background(), dir)
}

// WriteSnapshotWithContext wraps MultiTree.WriteSnapshotWithContext to add a lock.
func (db *DB) WriteSnapshotWithContext(ctx context.Context, dir string) error {
	db.mtx.Lock()
	defer db.mtx.Unlock()

	return writeSnapshotWithLimit(ctx, &db.MultiTree, dir, db.snapshotWriterLimit)
}

func snapshotName(version int64) string {
	return fmt.Sprintf("%s%020d", SnapshotPrefix, version)
}

func currentPath(root string) string {
	return filepath.Join(root, "current")
}

func currentTmpPath(root string) string {
	return filepath.Join(root, "current-tmp")
}

func currentVersion(root string) (int64, error) {
	name, err := os.Readlink(currentPath(root))
	if err != nil {
		return 0, err
	}

	version, err := parseVersion(name)
	if err != nil {
		return 0, err
	}

	return version, nil
}

func parseVersion(name string) (int64, error) {
	if !isSnapshotName(name) {
		return 0, fmt.Errorf("invalid snapshot name %s", name)
	}

	v, err := strconv.ParseInt(name[len(SnapshotPrefix):], 10, 32)
	if err != nil {
		return 0, fmt.Errorf("snapshot version overflows: %w", err)
	}

	return v, nil
}

// seekSnapshot find the biggest snapshot version that's smaller than or equal to the target version,
// returns 0 if not found.
func seekSnapshot(root string, targetVersion uint32) (int64, error) {
	var (
		snapshotVersion int64
		found           bool
	)
	if err := traverseSnapshots(root, false, func(version int64) (bool, error) {
		if version <= int64(targetVersion) {
			found = true
			snapshotVersion = version
			return true, nil
		}
		return false, nil
	}); err != nil {
		return 0, err
	}

	if !found {
		return 0, fmt.Errorf("target version is pruned: %d", targetVersion)
	}

	return snapshotVersion, nil
}

// firstSnapshotVersion returns the earliest snapshot name in the db
func firstSnapshotVersion(root string) (int64, error) {
	var (
		found   int64
		hasSnap bool
	)
	if err := traverseSnapshots(root, true, func(version int64) (bool, error) {
		found = version
		hasSnap = true
		return true, nil
	}); err != nil {
		return 0, err
	}

	if !hasSnap {
		return 0, errors.New("empty memiavl db")
	}

	return found, nil
}

func walPath(root string) string {
	return filepath.Join(root, "wal")
}

// init a empty memiavl db
//
// ```
// snapshot-0
//
//	commit_info
//
// current -> snapshot-0
// ```
func initEmptyDB(dir string, initialVersion uint32, chainId string) error {
	tmp := NewEmptyMultiTree(initialVersion, 0, chainId)
	snapshotDir := snapshotName(0)
	if err := writeSnapshotWithLimit(context.Background(), tmp, filepath.Join(dir, snapshotDir), DefaultSnapshotWriterLimit); err != nil {
		return err
	}
	return updateCurrentSymlink(dir, snapshotDir)
}

// within one call, at most writerLimit trees are written at once; concurrent calls
// don't share the limit. The pool lives only for the call, so no goroutine outlives it.
func writeSnapshotWithLimit(ctx context.Context, mtree *MultiTree, dir string, writerLimit int) error {
	pool := pond.New(writerLimit, writerLimit*10)
	defer pool.StopAndWait()
	return mtree.WriteSnapshotWithContext(ctx, dir, pool)
}

// updateCurrentSymlink creates or replace the current symblic link atomically.
// it could fail under concurrent usage for tmp file conflicts.
func updateCurrentSymlink(dir, snapshot string) error {
	tmpPath := currentTmpPath(dir)
	if err := os.Symlink(snapshot, tmpPath); err != nil {
		return err
	}
	// assuming file renaming operation is atomic
	if err := os.Rename(tmpPath, currentPath(dir)); err != nil {
		return err
	}

	return fsyncDir(dir)
}

// traverseSnapshots traverse the snapshot list in specified order.
func traverseSnapshots(dir string, ascending bool, callback func(int64) (bool, error)) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	process := func(entry os.DirEntry) (bool, error) {
		if !entry.IsDir() || !isSnapshotName(entry.Name()) {
			return false, nil
		}

		version, err := parseVersion(entry.Name())
		if err != nil {
			return true, fmt.Errorf("invalid snapshot name: %w", err)
		}

		return callback(version)
	}

	if ascending {
		for i := 0; i < len(entries); i++ {
			stop, err := process(entries[i])
			if stop || err != nil {
				return err
			}
		}
	} else {
		for i := len(entries) - 1; i >= 0; i-- {
			stop, err := process(entries[i])
			if stop || err != nil {
				return err
			}
		}
	}

	return nil
}

// fsyncDir makes prior renames/symlink swaps within it durable, not just
// visible, so a crash can't lose them while later operations persist.
func fsyncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// atomicRemoveDir is equavalent to `mv snapshot snapshot-tmp && rm -r snapshot-tmp`
func atomicRemoveDir(path string) error {
	tmpPath := path + TmpSuffix
	if err := os.Rename(path, tmpPath); err != nil {
		return err
	}

	return os.RemoveAll(tmpPath)
}

// SetInitialVersion rewrites snapshot-0 in place, and InitChain reruns on restart,
// so a snapshot-0 torn before any commit can be rebuilt; any other DB keeps loadErr.
func recoverTornGenesis(dir string, opts Options, chainId string, loadErr error) (*MultiTree, error) {
	genesis, err := isUncommittedGenesis(dir)
	if err != nil {
		return nil, errors.Join(loadErr, err)
	}
	if !genesis {
		return nil, loadErr
	}
	opts.Logger.Info("recreating snapshot-0, torn before any commit", "dir", dir)
	if err := initEmptyDB(dir, opts.InitialVersion, chainId); err != nil {
		return nil, errors.Join(loadErr, err)
	}
	return LoadMultiTree(currentPath(dir), opts.ZeroCopy, opts.CacheSize, chainId)
}

// isUncommittedGenesis reports whether snapshot-0 is the only snapshot and the WAL is empty.
func isUncommittedGenesis(dir string) (bool, error) {
	onlyGenesis := false
	if err := traverseSnapshots(dir, true, func(version int64) (bool, error) {
		onlyGenesis = version == 0
		return !onlyGenesis, nil
	}); err != nil {
		return false, err
	}
	if !onlyGenesis {
		return false, nil
	}
	last, err := walLastIndex(dir)
	return err == nil && last == 0, err
}

// walLastIndex reads the WAL without repairing it, so a live writer's log is left as is.
func walLastIndex(dir string) (uint64, error) {
	reader, err := openReadOnlyWAL(walPath(dir))
	if err != nil {
		return 0, err
	}
	last, err := reader.LastIndex()
	return last, errors.Join(err, reader.Close())
}

// createDBIfNotExist detects if db does not exist and try to initialize an empty one.
func createDBIfNotExist(dir string, initialVersion uint32, chainId string) error {
	_, err := os.Stat(filepath.Join(dir, "current", MetadataFileName))
	if err != nil && os.IsNotExist(err) {
		return initEmptyDB(dir, initialVersion, chainId)
	}
	return nil
}

type walEntry struct {
	index uint64
	data  WALEntry
}

func isSnapshotName(name string) bool {
	return strings.HasPrefix(name, SnapshotPrefix) && len(name) == SnapshotDirLen
}

// GetLatestVersion finds the latest version number without loading the whole db,
// it's needed for upgrade module to check store upgrades,
// it returns 0 if db don't exists or is empty.
func GetLatestVersion(dir string) (int64, error) {
	metadata, err := readMetadata(currentPath(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	lastIndex, err := walLastIndex(dir)
	if err != nil {
		return 0, err
	}
	if lastIndex == 0 {
		return metadata.CommitInfo.Version, nil
	}
	return walVersion(lastIndex, uint32(metadata.InitialVersion)), nil
}

func channelBatchRecv[T any](ch <-chan *T) []*T {
	// block if channel is empty
	item := <-ch
	if item == nil {
		// channel is closed
		return nil
	}

	remaining := len(ch)
	result := make([]*T, 0, remaining+1)
	result = append(result, item)
	for i := 0; i < remaining; i++ {
		result = append(result, <-ch)
	}

	return result
}

func writeEntry(batch *wal.Batch, logger Logger, lastIndex uint64, entry *walEntry) error {
	bz, err := entry.data.Marshal()
	if err != nil {
		return err
	}

	if entry.index <= lastIndex {
		logger.Error("commit old version idempotently", "lastIndex", lastIndex, "version", entry.index)
	} else {
		batch.Write(entry.index, bz)
	}
	return nil
}
