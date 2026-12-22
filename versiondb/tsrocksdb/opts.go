package tsrocksdb

import (
	"runtime"
	"slices"

	"github.com/linxGnu/grocksdb"
)

const (
	VersionDBCFName = "versiondb"
	defaultCFName   = "default"
)

// NewVersionDBOpts returns the options used for the versiondb column family.
// Free them only after every db or sst writer that uses them is closed or destroyed; the db keeps a raw pointer to their comparator.
// FIXME: we don't enable dict compression for SSTFileWriter, because otherwise the file writer won't report correct file size.
// https://github.com/facebook/rocksdb/issues/11146
func NewVersionDBOpts(sstFileWriter bool) *grocksdb.Options {
	opts := grocksdb.NewDefaultOptions()
	opts.SetCreateIfMissing(true)
	opts.SetNativeComparator(newNativeTSComparator())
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

func newDefaultDBOpts() *grocksdb.Options {
	opts := grocksdb.NewDefaultOptions()
	opts.SetCreateIfMissing(true)
	opts.SetCreateIfMissingColumnFamilies(true)
	return opts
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

// SSTFileWriter frees the options it was created with after the writer, which keeps a raw pointer to their comparator.
type SSTFileWriter struct {
	*grocksdb.SSTFileWriter
	envOpts *grocksdb.EnvOptions
	opts    *grocksdb.Options
}

// NewSSTFileWriter takes ownership of opts.
func NewSSTFileWriter(opts *grocksdb.Options) *SSTFileWriter {
	envOpts := grocksdb.NewDefaultEnvOptions()
	return &SSTFileWriter{grocksdb.NewSSTFileWriter(envOpts, opts), envOpts, opts}
}

func (w *SSTFileWriter) Destroy() {
	w.SSTFileWriter.Destroy()
	w.opts.Destroy()
	w.envOpts.Destroy()
}
