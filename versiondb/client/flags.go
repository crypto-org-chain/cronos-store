package client

import (
	"compress/zlib"
	"fmt"
	"io"
	"iter"

	"github.com/spf13/cobra"
)

const (
	IAVLV0 = iota
	IAVLV1
)

const (
	flagStartVersion     = "start-version"
	flagEndVersion       = "end-version"
	flagOutput           = "output"
	flagConcurrency      = "concurrency"
	flagCheck            = "check"
	flagSave             = "save"
	flagNoParseChangeset = "no-parse-changeset"
	flagChunkSize        = "chunk-size"
	flagVersionsPerPass  = "versions-per-pass"
	flagZlibLevel        = "zlib-level"
	flagSSTFileSize      = "sst-file-size"
	flagMoveFiles        = "move-files"
	flagStore            = "store"
	flagStores           = "stores"
	flagMaximumVersion   = "maximum-version"
	flagTargetVersion    = "target-version"
	flagSaveSnapshot     = "save-snapshot"
	flagLoadSnapshot     = "load-snapshot"
	flagSorterChunkSize  = "sorter-chunk-size"
	flagInitialVersion   = "initial-version"
	flagSDK64Compact     = "sdk64-compact"
	flagIAVLVersion      = "iavl-version"
	flagChainId          = "chain-id"
	flagRateLimit        = "rate-limit"
)

const (
	dumpStartVersionUsage = "The start version"
	dumpEndVersionUsage   = "The end version, exclusive, default to latestVersion+1"
)

func addVersionRangeFlags(cmd *cobra.Command, startUsage, endUsage string) {
	cmd.Flags().Int64(flagStartVersion, 0, startUsage)
	cmd.Flags().Int64(flagEndVersion, 0, endUsage)
}

// versionRange is the half-open range [start, end); an end of 0 leaves it open.
type versionRange struct {
	start, end int64
}

// chunks yields consecutive ranges of at most size versions; r.end must be resolved. It compares end-start with size so a huge size cannot overflow.
func (r versionRange) chunks(size int) iter.Seq[versionRange] {
	if size < 1 {
		panic(fmt.Sprintf("chunk size must be at least 1, got %d", size))
	}
	return func(yield func(versionRange) bool) {
		for start := r.start; start < r.end; {
			end := r.end
			if end-start > int64(size) {
				end = start + int64(size)
			}
			if !yield(versionRange{start: start, end: end}) {
				return
			}
			start = end
		}
	}
}

func getZlibLevelFlag(cmd *cobra.Command) (int, error) {
	v, err := cmd.Flags().GetInt(flagZlibLevel)
	if err != nil {
		return 0, err
	}
	if v < zlib.NoCompression || v > zlib.BestCompression {
		return 0, fmt.Errorf("invalid --%s: %d, must be between %d and %d", flagZlibLevel, v, zlib.NoCompression, zlib.BestCompression)
	}
	return v, nil
}

func getPositiveIntFlag(cmd *cobra.Command, name string) (int, error) {
	v, err := cmd.Flags().GetInt(name)
	if err != nil {
		return 0, err
	}
	if v < 1 {
		return 0, fmt.Errorf("invalid --%s: %d, must be at least 1", name, v)
	}
	return v, nil
}

func parseVersionRange(cmd *cobra.Command) (versionRange, error) {
	start, err := cmd.Flags().GetInt64(flagStartVersion)
	if err != nil {
		return versionRange{}, err
	}
	end, err := cmd.Flags().GetInt64(flagEndVersion)
	if err != nil {
		return versionRange{}, err
	}
	if start < 0 {
		return versionRange{}, fmt.Errorf("invalid start version: %d", start)
	}
	if end < 0 {
		return versionRange{}, fmt.Errorf("invalid end version: %d", end)
	}
	return versionRange{start: start, end: end}, nil
}

// resolve closes an open end at latest+1; latest is called only for an open end.
func (r versionRange) resolve(out io.Writer, latest func() (int64, error)) (versionRange, error) {
	if r.end != 0 {
		return r, nil
	}
	v, err := latest()
	if err != nil {
		return versionRange{}, err
	}
	r.end = v + 1
	fmt.Fprintln(out, "end version not specified, default to latest version + 1,", r.end)
	return r, nil
}

// checkNonEmpty is for commands where an empty range means a wrong flag, not nothing new to export.
func (r versionRange) checkNonEmpty() error {
	if r.end <= r.start {
		return fmt.Errorf("invalid version range: %d >= %d", r.start, r.end)
	}
	return nil
}

func (r versionRange) beforeStart(version int64) bool {
	return version < r.start
}

func (r versionRange) atOrAfterEnd(version int64) bool {
	return r.end > 0 && version >= r.end
}
