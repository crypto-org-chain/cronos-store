package client

import (
	"fmt"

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

// addVersionRangeFlags registers the flags getVersionRange reads.
func addVersionRangeFlags(cmd *cobra.Command, startUsage, endUsage string) {
	cmd.Flags().Int64(flagStartVersion, 0, startUsage)
	cmd.Flags().Int64(flagEndVersion, 0, endUsage)
}

// getVersionRange returns the start and exclusive end versions; an end of 0 means unset.
func getVersionRange(cmd *cobra.Command) (start, end int64, err error) {
	if start, err = cmd.Flags().GetInt64(flagStartVersion); err != nil {
		return 0, 0, err
	}
	if end, err = cmd.Flags().GetInt64(flagEndVersion); err != nil {
		return 0, 0, err
	}
	if start < 0 {
		return 0, 0, fmt.Errorf("invalid start version: %d", start)
	}
	if end < 0 {
		return 0, 0, fmt.Errorf("invalid end version: %d", end)
	}
	return start, end, nil
}
