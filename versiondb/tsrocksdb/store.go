package tsrocksdb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb"
	"github.com/linxGnu/grocksdb"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

const (
	TimestampSize = 8

	StorePrefixTpl   = storeKeyHead + "%s" + storeKeySep
	storeKeyHead     = "s/k:"
	storeKeySep      = "/"
	latestVersionKey = "s/latest"

	ImportCommitBatchSize = 10000
)

var (
	errKeyEmpty = errors.New("key cannot be empty")

	_ versiondb.VersionStore = Store{}

	defaultWriteOpts     = grocksdb.NewDefaultWriteOptions()
	defaultSyncWriteOpts = grocksdb.NewDefaultWriteOptions()
	defaultReadOpts      = grocksdb.NewDefaultReadOptions()

	// latestReadOpts is shared by concurrent reads and must never be mutated; per-call options measurably slow latest Gets, unlike versioned ones.
	latestReadOpts = newTSReadOptions(nil)
)

func init() {
	defaultSyncWriteOpts.SetSync(true)
}

type Store struct {
	db       *grocksdb.DB
	cfHandle *grocksdb.ColumnFamilyHandle
	// options the db was opened with, freed after it closes; nil when the caller opened the db
	opts []*grocksdb.Options

	// see: https://github.com/crypto-org-chain/cronos-store/issues/1683
	skipVersionZero bool
}

// NewStore opens versiondb; Close frees the options it opened with.
func NewStore(dir string) (Store, error) {
	return openStore(dir, newDefaultDBOpts(), grocksdb.OpenDbColumnFamilies)
}

// NewReadOnlyStore opens versiondb in read-only mode; Close frees the options it opened with.
func NewReadOnlyStore(dir string, errorIfWalFileExists bool) (Store, error) {
	return openStore(dir, grocksdb.NewDefaultOptions(), func(opts *grocksdb.Options, dir string, cfNames []string, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
		return grocksdb.OpenDbForReadOnlyColumnFamilies(opts, dir, cfNames, cfOpts, errorIfWalFileExists)
	})
}

// OpenVersionDB opens versiondb, the default column family is used for metadata,
// actually key-value pairs are stored on another column family named with "versiondb",
// which has user-defined timestamp enabled.
// The options the db is opened with stay allocated for the life of the process; use NewStore to free them on Close.
func OpenVersionDB(dir string) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
	s, err := NewStore(dir)
	return s.db, s.cfHandle, err
}

// OpenVersionDBForReadOnly open versiondb in readonly mode.
// The options the db is opened with stay allocated for the life of the process; use NewReadOnlyStore to free them on Close.
func OpenVersionDBForReadOnly(dir string, errorIfWalFileExists bool) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
	s, err := NewReadOnlyStore(dir, errorIfWalFileExists)
	return s.db, s.cfHandle, err
}

// OpenVersionDBAndTrimHistory opens versiondb similar to `OpenVersionDB`,
// but it also trim the versions newer than target one, can be used for rollback.
// The options the db is opened with stay allocated for the life of the process; no Store variant frees them.
func OpenVersionDBAndTrimHistory(dir string, version int64) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
	ts := encodeTS(uint64(version))

	s, err := openStore(dir, newDefaultDBOpts(), func(opts *grocksdb.Options, dir string, cfNames []string, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
		return grocksdb.OpenDbAndTrimHistory(opts, dir, cfNames, cfOpts, ts)
	})
	return s.db, s.cfHandle, err
}

type openFunc func(opts *grocksdb.Options, dir string, cfNames []string, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error)

// openStore takes ownership of opts; the returned store frees them, and the versiondb column family options, after the db closes.
func openStore(dir string, opts *grocksdb.Options, open openFunc) (Store, error) {
	owned := []*grocksdb.Options{opts, NewVersionDBOpts(false)}
	db, cfHandles, err := open(opts, dir, []string{defaultCFName, VersionDBCFName}, owned)
	if err != nil {
		destroyOpts(owned)
		return Store{}, err
	}
	// the db keeps its own handle for the default column family
	cfHandles[0].Destroy()
	return Store{db: db, cfHandle: cfHandles[1], opts: owned}, nil
}

func destroyOpts(opts []*grocksdb.Options) {
	for _, o := range opts {
		o.Destroy()
	}
}

func NewStoreWithDB(db *grocksdb.DB, cfHandle *grocksdb.ColumnFamilyHandle) Store {
	return Store{
		db:       db,
		cfHandle: cfHandle,
	}
}

func (s *Store) SetSkipVersionZero(skip bool) {
	s.skipVersionZero = skip
}

func (s Store) SetLatestVersion(version int64) error {
	ts := encodeTS(uint64(version))
	return s.db.Put(defaultWriteOpts, []byte(latestVersionKey), ts)
}

// PutAtVersion implements VersionStore interface
func (s Store) PutAtVersion(version int64, changeSet []*types.StoreKVPair) error {
	ts := encodeTS(uint64(version))

	batch := grocksdb.NewWriteBatch()
	defer batch.Destroy()
	batch.Put([]byte(latestVersionKey), ts)

	var key []byte
	for _, pair := range changeSet {
		key = appendStoreKey(key[:0], pair.StoreKey, pair.Key)
		if pair.Delete {
			batch.DeleteCFWithTS(s.cfHandle, key, ts)
		} else {
			batch.PutCFWithTS(s.cfHandle, key, ts, pair.Value)
		}
	}

	return s.db.Write(defaultSyncWriteOpts, batch)
}

func (s Store) GetAtVersionSlice(storeKey string, key []byte, version *int64) (*grocksdb.Slice, error) {
	key = prependStoreKey(storeKey, key)
	if version == nil {
		return s.getSlice(latestReadOpts, key)
	}

	readOpts := newTSReadOptions(version)
	defer readOpts.Destroy() // the returned Slice owns its own copy, so it does not reference readOpts
	return s.getSlice(readOpts, key)
}

func (s Store) getSlice(readOpts *grocksdb.ReadOptions, key []byte) (*grocksdb.Slice, error) {
	if !s.skipVersionZero {
		return s.db.GetCF(readOpts, s.cfHandle, key)
	}

	value, ts, err := s.db.GetCFWithTS(readOpts, s.cfHandle, key)
	if err != nil {
		return nil, err
	}
	defer ts.Free()

	if value.Exists() && binary.LittleEndian.Uint64(ts.Data()) == 0 {
		value.Free() // not returned to the caller on this path; free the C buffer
		return grocksdb.NewSlice(nil, 0), nil
	}
	return value, nil
}

// GetAtVersion implements VersionStore interface
func (s Store) GetAtVersion(storeKey string, key []byte, version *int64) ([]byte, error) {
	slice, err := s.GetAtVersionSlice(storeKey, key, version)
	if err != nil {
		return nil, err
	}
	return moveSliceToBytes(slice), nil
}

// HasAtVersion implements VersionStore interface
func (s Store) HasAtVersion(storeKey string, key []byte, version *int64) (bool, error) {
	slice, err := s.GetAtVersionSlice(storeKey, key, version)
	if err != nil {
		return false, err
	}
	defer slice.Free()
	return slice.Exists(), nil
}

// GetLatestVersion returns the latest version stored in plain state,
// it's committed after the changesets, so the data for this version is guaranteed to be persisted.
// returns 0 if the key doesn't exist.
func (s Store) GetLatestVersion() (int64, error) {
	bz, err := s.db.GetBytes(defaultReadOpts, []byte(latestVersionKey))
	if err != nil {
		return 0, err
	}
	if len(bz) == 0 {
		return 0, nil
	}
	return int64(binary.LittleEndian.Uint64(bz)), nil
}

// IteratorAtVersion implements VersionStore interface
func (s Store) IteratorAtVersion(storeKey string, start, end []byte, version *int64) (versiondb.Iterator, error) {
	return s.iteratorAtVersion(storeKey, start, end, version, false)
}

// ReverseIteratorAtVersion implements VersionStore interface
func (s Store) ReverseIteratorAtVersion(storeKey string, start, end []byte, version *int64) (versiondb.Iterator, error) {
	return s.iteratorAtVersion(storeKey, start, end, version, true)
}

// With iter_start_ts set, iterator keys are internal keys: store prefix | key | timestamp | 8-byte trailer, entry type in its low byte.
// versiondb writes only put and delete-with-timestamp entries, so other types are reported as errors.
const (
	internalKeyTrailerSize = 8

	entryTypeValue                 = 0x1
	entryTypeDeletionWithTimestamp = 0x14
)

// IterateHistory calls fn for each write and delete in storeKey at a version in [startVersion, endVersion),
// in key order and newest version first per key, in one pass over the store; fn owns the pair.
// Version 0 is left out after SetSkipVersionZero(true).
func (s Store) IterateHistory(storeKey string, startVersion, endVersion int64, fn func(version int64, pair *iavl.KVPair) error) error {
	if startVersion < 0 || startVersion >= endVersion {
		return fmt.Errorf("invalid version range [%d, %d)", startVersion, endVersion)
	}
	if s.skipVersionZero {
		startVersion = max(startVersion, 1)
	}

	lastVersion := endVersion - 1
	readOpts := newStoreReadOptions(storeKey, nil, nil, &lastVersion)
	defer readOpts.Destroy()
	readOpts.SetIterStartTimestamp(encodeTS(uint64(startVersion)))

	it := s.db.NewIteratorCF(readOpts, s.cfHandle)
	defer it.Close()

	// RocksDB returns only the newest rewrite of a key at one version, so no dedupe is needed
	prefixLen := storeKeyPrefixLen(storeKey)
	minLen := prefixLen + TimestampSize + internalKeyTrailerSize
	for it.SeekToFirst(); it.Valid(); it.Next() {
		ikey := it.KeySlice().Data()
		if len(ikey) < minLen {
			return fmt.Errorf("invalid internal key length: %X, store: %s", ikey, storeKey)
		}
		trailerStart := len(ikey) - internalKeyTrailerSize
		tsStart := trailerStart - TimestampSize
		// decoded from the key because TimestampSlice costs another cgo call per entry
		version := int64(binary.LittleEndian.Uint64(ikey[tsStart:trailerStart]))
		pair := &iavl.KVPair{Key: copyBytes(ikey[prefixLen:tsStart])}
		switch entryType := ikey[trailerStart]; entryType {
		case entryTypeValue:
			pair.Value = copyBytes(it.ValueSlice().Data())
		case entryTypeDeletionWithTimestamp:
			pair.Delete = true
		default:
			return fmt.Errorf("unexpected entry type %#x, key: %X, store: %s", entryType, pair.Key, storeKey)
		}
		if err := fn(version, pair); err != nil {
			return err
		}
	}
	return it.Err()
}

// FeedChangeSet is used to migrate legacy change sets into versiondb
func (s Store) FeedChangeSet(version int64, store string, changeSet *iavl.ChangeSet) error {
	ts := encodeTS(uint64(version))

	batch := grocksdb.NewWriteBatch()
	defer batch.Destroy()

	var key []byte
	for _, pair := range changeSet.Pairs {
		key = appendStoreKey(key[:0], store, pair.Key)

		if pair.Delete {
			batch.DeleteCFWithTS(s.cfHandle, key, ts)
		} else {
			batch.PutCFWithTS(s.cfHandle, key, ts, pair.Value)
		}
	}

	return s.db.Write(defaultWriteOpts, batch)
}

// Import writes the streamed entries at the given version. It does not mark the
// version as latest; callers must call SetLatestVersion once the stream has been
// fully consumed.
func (s Store) Import(version int64, ch <-chan versiondb.ImportEntry) error {
	batch := grocksdb.NewWriteBatch()
	defer batch.Destroy()

	ts := encodeTS(uint64(version))

	var (
		counter int
		key     []byte
	)
	for entry := range ch {
		key = appendStoreKey(key[:0], entry.StoreKey, entry.Key)
		batch.PutCFWithTS(s.cfHandle, key, ts, entry.Value)

		counter++
		if counter%ImportCommitBatchSize == 0 {
			if err := s.db.Write(defaultWriteOpts, batch); err != nil {
				return err
			}
			batch.Clear()
		}
	}

	if batch.Count() > 0 {
		if err := s.db.Write(defaultWriteOpts, batch); err != nil {
			return err
		}
	}

	return nil
}

func (s Store) Flush() error {
	opts := grocksdb.NewDefaultFlushOptions()
	defer opts.Destroy()

	return errors.Join(
		s.db.Flush(opts),
		s.db.FlushCF(s.cfHandle, opts),
	)
}

// IngestExternalFile ingests sst files into the versiondb column family.
func (s Store) IngestExternalFile(files []string, moveFiles bool) error {
	opts := grocksdb.NewDefaultIngestExternalFileOptions()
	defer opts.Destroy()
	opts.SetMoveFiles(moveFiles)
	return s.db.IngestExternalFileCF(s.cfHandle, files, opts)
}

// Close does not flush the memtable; call Flush first if durability is needed.
// Close releases the db and cfHandle, also ones passed to NewStoreWithDB; grocksdb crashes if either is released twice.
func (s Store) Close() error {
	s.cfHandle.Destroy()
	s.db.Close()
	destroyOpts(s.opts)
	return nil
}

// FixData fixes wrong data written in versiondb due to rocksdb upgrade, the operation is idempotent.
// see: https://github.com/crypto-org-chain/cronos-store/issues/1683
// call this before `SetSkipVersionZero(true)`.
func (s Store) FixData(storeNames []string, dryRun bool) error {
	for _, storeName := range storeNames {
		if err := s.fixDataStore(storeName, dryRun); err != nil {
			return err
		}
	}
	if dryRun {
		return nil
	}
	return s.Flush()
}

// fixDataStore iterate the wrong data at version 0, parse the timestamp from the key and write it again.
func (s Store) fixDataStore(storeName string, dryRun bool) error {
	pairs, err := s.loadWrongData(storeName)
	if err != nil {
		return err
	}

	var batch *grocksdb.WriteBatch
	if !dryRun {
		batch = grocksdb.NewWriteBatch()
		defer batch.Destroy()
	}

	readOpts := grocksdb.NewDefaultReadOptions()
	defer readOpts.Destroy()
	var realKey []byte
	for _, pair := range pairs {
		realKey = appendStoreKey(realKey[:0], storeName, pair.Key)

		readOpts.SetTimestamp(pair.Timestamp)
		oldValue, oldTimestamp, err := s.db.GetCFWithTS(readOpts, s.cfHandle, realKey)
		if err != nil {
			return err
		}

		clean := bytes.Equal(oldValue.Data(), pair.Value) && bytes.Equal(oldTimestamp.Data(), pair.Timestamp)
		oldValue.Free()
		oldTimestamp.Free()
		if clean {
			continue
		}

		if dryRun {
			fmt.Printf("fix data: %s, key: %X, ts: %X\n", storeName, pair.Key, pair.Timestamp)
		} else {
			batch.PutCFWithTS(s.cfHandle, realKey, pair.Timestamp, pair.Value)
		}
	}

	if !dryRun {
		return s.db.Write(defaultSyncWriteOpts, batch)
	}

	return nil
}

type KVPairWithTS struct {
	Key       []byte
	Value     []byte
	Timestamp []byte
}

func (s Store) loadWrongData(storeName string) ([]KVPairWithTS, error) {
	var version int64
	iter, err := s.IteratorAtVersion(storeName, nil, nil, &version)
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var pairs []KVPairWithTS
	for ; iter.Valid(); iter.Next() {
		if binary.LittleEndian.Uint64(iter.Timestamp()) != 0 {
			// FIXME: https://github.com/crypto-org-chain/cronos-store/issues/1689
			continue
		}

		key := iter.Key()
		if len(key) < TimestampSize {
			return nil, fmt.Errorf("invalid key length: %X, store: %s", key, storeName)
		}

		ts := key[len(key)-TimestampSize:]
		key = key[:len(key)-TimestampSize]
		pairs = append(pairs, KVPairWithTS{
			Key:       key,
			Value:     iter.Value(),
			Timestamp: ts,
		})
	}

	return pairs, nil
}

func newTSReadOptions(version *int64) *grocksdb.ReadOptions {
	var ver uint64
	if version == nil {
		ver = math.MaxUint64
	} else {
		ver = uint64(*version)
	}

	readOpts := grocksdb.NewDefaultReadOptions()
	readOpts.SetTimestamp(encodeTS(ver))
	return readOpts
}

// newStoreReadOptions bounds iteration to storeKey's [start, end), so rocksdb skips other stores and deleted tails.
func newStoreReadOptions(storeKey string, start, end []byte, version *int64) *grocksdb.ReadOptions {
	lower := prependStoreKey(storeKey, start)
	var upper []byte
	if end == nil {
		upper = cpIncr(lower[:storeKeyPrefixLen(storeKey)])
	} else {
		upper = prependStoreKey(storeKey, end)
	}

	readOpts := newTSReadOptions(version)
	readOpts.SetIterateLowerBound(lower)
	readOpts.SetIterateUpperBound(upper)
	return readOpts
}

// encodeTS returns version in the 8-byte form used for rocksdb timestamps and the latest version record.
func encodeTS(version uint64) []byte {
	ts := make([]byte, TimestampSize)
	binary.LittleEndian.PutUint64(ts, version)
	return ts
}

// prependStoreKey always allocates; use appendStoreKey to reuse a buffer.
func prependStoreKey(storeKey string, key []byte) []byte {
	return appendStoreKey(make([]byte, 0, storeKeyPrefixLen(storeKey)+len(key)), storeKey, key)
}

func storeKeyPrefixLen(storeKey string) int {
	return len(storeKeyHead) + len(storeKey) + len(storeKeySep)
}

// appendStoreKey appends key with its StorePrefixTpl prefix to dst; write batches copy keys, so a reused dst is safe there.
func appendStoreKey(dst []byte, storeKey string, key []byte) []byte {
	dst = append(dst, storeKeyHead...)
	dst = append(dst, storeKey...)
	dst = append(dst, storeKeySep...)
	return append(dst, key...)
}

// Returns a slice of the same length (big endian)
// except incremented by one.
// Returns nil on overflow (e.g. if bz bytes are all 0xFF)
// CONTRACT: len(bz) > 0
func cpIncr(bz []byte) (ret []byte) {
	if len(bz) == 0 {
		panic("cpIncr expects non-zero bz length")
	}
	ret = make([]byte, len(bz))
	copy(ret, bz)
	for i := len(bz) - 1; i >= 0; i-- {
		if ret[i] < byte(0xFF) {
			ret[i]++
			return ret
		}
		ret[i] = byte(0x00)
		if i == 0 {
			// Overflow
			return nil
		}
	}
	return nil
}
