package client

import (
	dbm "github.com/cosmos/cosmos-db"
	"github.com/linxGnu/grocksdb"
	"github.com/spf13/cobra"
)

// Options defines the customizable settings of ChangeSetGroupCmd
type Options struct {
	DefaultStores  []string
	OpenReadOnlyDB func(home string, backend dbm.BackendType) (dbm.DB, error)
	// AppRocksDBOptions must return new options on each call; the caller owns and frees them.
	AppRocksDBOptions func(sstFileWriter bool) *grocksdb.Options
}

func ChangeSetGroupCmd(opts Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "changeset",
		Short: "dump and manage change sets files and ingest into versiondb",
	}
	cmd.AddCommand(
		ListDefaultStoresCmd(opts.DefaultStores),
		DumpChangeSetCmd(opts),
		DumpMemiavlChangeSetCmd(opts),
		PrintChangeSetCmd(),
		VerifyChangeSetCmd(opts.DefaultStores),
		BuildVersionDBSSTCmd(opts.DefaultStores),
		IngestVersionDBSSTCmd(),
		CompactVersionDBCmd(),
		ChangeSetToVersionDBCmd(),
		RestoreAppDBCmd(opts),
		RestoreVersionDBCmd(),
		FixDataCmd(opts.DefaultStores),
		DumpVersionDBChangeSetCmd(opts.DefaultStores),
	)
	return cmd
}
