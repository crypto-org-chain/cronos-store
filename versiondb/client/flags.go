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

// Range is the half-open range [Start, End); an End of 0 leaves it open until resolved.
type Range struct {
	Start, End int64
}

// chunks yields consecutive ranges of at most size versions; r.End must be resolved. It compares end-start with size so a huge size cannot overflow.
func (r Range) chunks(size int) iter.Seq[Range] {
	if size < 1 {
		panic(fmt.Sprintf("chunk size must be at least 1, got %d", size))
	}
	return func(yield func(Range) bool) {
		for start := r.Start; start < r.End; {
			end := r.End
			if end-start > int64(size) {
				end = start + int64(size)
			}
			if !yield(Range{Start: start, End: end}) {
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

func parseVersionRange(cmd *cobra.Command) (Range, error) {
	start, err := cmd.Flags().GetInt64(flagStartVersion)
	if err != nil {
		return Range{}, err
	}
	end, err := cmd.Flags().GetInt64(flagEndVersion)
	if err != nil {
		return Range{}, err
	}
	if start < 0 {
		return Range{}, fmt.Errorf("invalid start version: %d", start)
	}
	if end < 0 {
		return Range{}, fmt.Errorf("invalid end version: %d", end)
	}
	return Range{Start: start, End: end}, nil
}

// resolve closes an open end at latest+1; latest is called only for an open end.
func (r Range) resolve(out io.Writer, latest func() (int64, error)) (Range, error) {
	if r.End != 0 {
		return r, nil
	}
	v, err := latest()
	if err != nil {
		return Range{}, err
	}
	r.End = v + 1
	fmt.Fprintln(out, "end version not specified, default to latest version + 1,", r.End)
	return r, nil
}

// checkNonEmpty is for commands where an empty range means a wrong flag, not nothing new to export.
func (r Range) checkNonEmpty() error {
	if r.End <= r.Start {
		return fmt.Errorf("invalid version range: %d >= %d", r.Start, r.End)
	}
	return nil
}

func (r Range) beforeStart(version int64) bool {
	return version < r.Start
}

func (r Range) atOrAfterEnd(version int64) bool {
	return r.End > 0 && version >= r.End
}
