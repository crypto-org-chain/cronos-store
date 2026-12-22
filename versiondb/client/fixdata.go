package client

import (
	"fmt"

	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/spf13/cobra"
)

const (
	FlagDryRun = "dry-run"
	FlagStore  = "store-name"
)

func FixDataCmd(defaultStores []string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fixdata <dir>",
		Args:  cobra.ExactArgs(1),
		Short: "Fix wrong data in versiondb, see: https://github.com/crypto-org-chain/cronos-store/issues/1683",
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := args[0]
			dryRun, err := cmd.Flags().GetBool(FlagDryRun)
			if err != nil {
				return err
			}
			stores, err := cmd.Flags().GetStringArray(FlagStore)
			if err != nil {
				return err
			}
			for _, store := range stores {
				if err := checkStoreName(store); err != nil {
					return fmt.Errorf("--%s: %w", FlagStore, err)
				}
			}
			if len(stores) == 0 {
				stores = defaultStores
			}
			if len(stores) == 0 {
				return errNoStores
			}

			var versionDB tsrocksdb.Store
			if dryRun {
				versionDB, err = tsrocksdb.NewReadOnlyStore(dir, false)
			} else {
				versionDB, err = tsrocksdb.NewStore(dir)
			}
			if err != nil {
				return err
			}
			defer versionDB.Close()

			return versionDB.FixData(stores, dryRun)
		},
	}

	cmd.Flags().Bool(FlagDryRun, false, "Dry run, do not write to the database, open the database in read-only mode.")
	cmd.Flags().StringArray(FlagStore, []string{}, "Store names to fix, if not specified, all stores will be fixed.")
	return cmd
}
