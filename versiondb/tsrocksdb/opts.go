package tsrocksdb

import (
	"encoding/binary"
	"runtime"
	"slices"

	"github.com/linxGnu/grocksdb"
)

const (
	VersionDBCFName = "versiondb"
	defaultCFName   = "default"
)

// NewVersionDBOpts returns the options used for the versiondb column family.
// FIXME: we don't enable dict compression for SSTFileWriter, because otherwise the file writer won't report correct file size.
// https://github.com/facebook/rocksdb/issues/11146
func NewVersionDBOpts(sstFileWriter bool) *grocksdb.Options {
	opts := grocksdb.NewDefaultOptions()
	opts.SetCreateIfMissing(true)
	opts.SetComparator(CreateTSComparator())
	opts.IncreaseParallelism(runtime.NumCPU())
	opts.OptimizeLevelStyleCompaction(512 * 1024 * 1024)
	opts.SetTargetFileSizeMultiplier(2)
	opts.SetLevelCompactionDynamicLevelBytes(true)

	// block based table options
	bbto := grocksdb.NewDefaultBlockBasedTableOptions()

	// 1G block cache
	bbto.SetBlockSize(32 * 1024)
	cache := grocksdb.NewLRUCache(1 << 30)
	bbto.SetBlockCache(cache)

	bbto.SetFilterPolicy(grocksdb.NewRibbonHybridFilterPolicy(9.9, 1))
	bbto.SetIndexType(grocksdb.KBinarySearchWithFirstKey)
	bbto.SetOptimizeFiltersForMemory(true)
	opts.SetBlockBasedTableFactory(bbto)
	// the table factory keeps its own references to the cache and filter policy, and Options.Destroy never frees these handles
	bbto.Destroy()
	cache.Destroy()
	// improve sst file creation speed: compaction or sst file writer.
	opts.SetCompressionOptionsParallelThreads(4)

	if !sstFileWriter {
		// OptimizeLevelStyleCompaction leaves L0/L1 uncompressed, but flushed files with no key overlap
		// (e.g. from restore-versiondb) are moved down to the bottommost level as is.
		levels := slices.Repeat([]grocksdb.CompressionType{grocksdb.LZ4Compression}, opts.GetNumLevels())
		levels[0], levels[1] = grocksdb.ZSTDCompression, grocksdb.ZSTDCompression
		opts.SetCompressionPerLevel(levels)

		// compression options at bottommost level
		opts.SetBottommostCompression(grocksdb.ZSTDCompression)
		compressOpts := grocksdb.NewDefaultCompressionOptions()
		compressOpts.MaxDictBytes = 112640 // 110k
		compressOpts.Level = 12
		opts.SetBottommostCompressionOptions(compressOpts, true)
		opts.SetBottommostCompressionOptionsZstdMaxTrainBytes(compressOpts.MaxDictBytes*100, true)
	}
	return opts
}

// OpenVersionDB opens versiondb, the default column family is used for metadata,
// actually key-value pairs are stored on another column family named with "versiondb",
// which has user-defined timestamp enabled.
// The versiondb column family options stay allocated for the life of the process; NewStore frees them on Close.
func OpenVersionDB(dir string) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
	db, cfHandle, _, err := openVersionDB(dir, newDefaultDBOpts())
	return db, cfHandle, err
}

func newDefaultDBOpts() *grocksdb.Options {
	opts := grocksdb.NewDefaultOptions()
	opts.SetCreateIfMissing(true)
	opts.SetCreateIfMissingColumnFamilies(true)
	return opts
}

func openVersionDB(dir string, opts *grocksdb.Options) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, *grocksdb.Options, error) {
	return openWithVersionDBOpts(opts, func(opts *grocksdb.Options, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
		return grocksdb.OpenDbColumnFamilies(opts, dir, []string{defaultCFName, VersionDBCFName}, cfOpts)
	})
}

// openWithVersionDBOpts consumes opts and returns the versiondb column family options, which the caller must destroy after db.Close:
// the open db keeps a raw pointer to the comparator they own.
func openWithVersionDBOpts(
	opts *grocksdb.Options,
	open func(opts *grocksdb.Options, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error),
) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, *grocksdb.Options, error) {
	// safe only while opts sets no comparator, prefix extractor, compaction filter, merge operator or env, which the db would still point to
	defer opts.Destroy()
	cfOpts := NewVersionDBOpts(false)
	db, cfHandles, err := open(opts, []*grocksdb.Options{opts, cfOpts})
	if err != nil {
		cfOpts.Destroy()
		return nil, nil, nil, err
	}
	// the db keeps its own handle for the default column family
	cfHandles[0].Destroy()
	return db, cfHandles[1], cfOpts, nil
}

func compactionDBOpts(rateBytesPerSec int64) *grocksdb.Options {
	opts := grocksdb.NewDefaultOptions()
	// a manual compaction otherwise runs on a single thread
	opts.SetMaxSubcompactions(uint32(runtime.NumCPU()))
	if rateBytesPerSec > 0 {
		// refill period and fairness are rocksdb's defaults; SetRateLimiter takes ownership of the limiter
		opts.SetRateLimiter(grocksdb.NewGenericRateLimiter(rateBytesPerSec, 100_000, 10, grocksdb.RateLimiterModeWritesOnly, false))
	}
	return opts
}

// OpenVersionDBForReadOnly open versiondb in readonly mode.
// The versiondb column family options stay allocated for the life of the process; NewStore frees them on Close.
func OpenVersionDBForReadOnly(dir string, errorIfWalFileExists bool) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
	db, cfHandle, _, err := openWithVersionDBOpts(grocksdb.NewDefaultOptions(), func(opts *grocksdb.Options, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
		return grocksdb.OpenDbForReadOnlyColumnFamilies(
			opts, dir, []string{defaultCFName, VersionDBCFName}, cfOpts, errorIfWalFileExists,
		)
	})
	return db, cfHandle, err
}

// OpenVersionDBAndTrimHistory opens versiondb similar to `OpenVersionDB`,
// but it also trim the versions newer than target one, can be used for rollback.
// The versiondb column family options stay allocated for the life of the process; NewStore frees them on Close.
func OpenVersionDBAndTrimHistory(dir string, version int64) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
	var ts [TimestampSize]byte
	binary.LittleEndian.PutUint64(ts[:], uint64(version))

	db, cfHandle, _, err := openWithVersionDBOpts(newDefaultDBOpts(), func(opts *grocksdb.Options, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
		return grocksdb.OpenDbAndTrimHistory(opts, dir, []string{defaultCFName, VersionDBCFName}, cfOpts, ts[:])
	})
	return db, cfHandle, err
}
