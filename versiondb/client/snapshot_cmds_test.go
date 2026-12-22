package client

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"time"

	"github.com/crypto-org-chain/cronos-store/memiavl"
	"github.com/linxGnu/grocksdb"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/suite"
)

type SnapshotCmdsSuite struct {
	suite.Suite
}

func TestSnapshotCmdsSuite(t *testing.T) {
	suite.Run(t, new(SnapshotCmdsSuite))
}

func (s *SnapshotCmdsSuite) TestSnapshotsClosed() {
	// a GC cycle would finalize a leaked snapshot's files and hide the leak
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	const chainID = "test_chain"
	stores := []string{testStoreKey, testOtherStoreKey}
	dbDir := filepath.Join(s.T().TempDir(), "memiavl.db")
	db, err := memiavl.Load(dbDir, memiavl.Options{CreateIfMissing: true, InitialStores: stores}, chainID)
	s.Require().NoError(err)
	var changeSets []*memiavl.NamedChangeSet
	for _, store := range stores {
		var pairs []*memiavl.KVPair
		for i := 0; i < 10; i++ {
			pairs = append(pairs, &memiavl.KVPair{Key: fmt.Appendf(nil, "k%d", i), Value: []byte("v")})
		}
		changeSets = append(changeSets, &memiavl.NamedChangeSet{Name: store, Changeset: memiavl.ChangeSet{Pairs: pairs}})
	}
	s.Require().NoError(db.ApplyChangeSets(changeSets))
	_, err = db.Commit()
	s.Require().NoError(err)
	s.Require().NoError(db.RewriteSnapshot())
	s.Require().NoError(db.Close())
	snapshotDir := filepath.Join(dbDir, "current")

	// a directory at the first store's sst path fails its task; with --concurrency 1 the pool then skips the second
	restoreOpts := Options{
		DefaultStores: stores,
		AppRocksDBOptions: func(bool) *grocksdb.Options {
			opts := grocksdb.NewDefaultOptions()
			opts.SetCreateIfMissing(true)
			return opts
		},
	}
	failingIAVLDir := s.T().TempDir()
	s.Require().NoError(os.Mkdir(filepath.Join(failingIAVLDir, fmt.Sprintf(StoreSSTFileName, testStoreKey, 0)), 0o700))

	testCases := []struct {
		name      string
		newCmd    func() *cobra.Command
		args      []string
		expErrMsg string
	}{
		{
			name:   "verify closes the loaded snapshot",
			newCmd: func() *cobra.Command { return VerifyChangeSetCmd(stores) },
			args:   []string{s.T().TempDir(), "--" + flagLoadSnapshot, snapshotDir, "--" + flagChainId, chainID},
		},
		{
			name:      "restore-app-db closes opened snapshots when a later one fails",
			newCmd:    func() *cobra.Command { return RestoreAppDBCmd(restoreOpts) },
			args:      []string{snapshotDir, s.T().TempDir(), "--" + flagStores, testStoreKey + " missing"},
			expErrMsg: "open snapshot fail",
		},
		{
			name:   "restore-app-db closes snapshots after a successful restore",
			newCmd: func() *cobra.Command { return RestoreAppDBCmd(restoreOpts) },
			args:   []string{snapshotDir, s.T().TempDir()},
		},
		{
			name:      "restore-app-db closes the snapshots of tasks skipped after a task fails",
			newCmd:    func() *cobra.Command { return RestoreAppDBCmd(restoreOpts) },
			args:      []string{snapshotDir, failingIAVLDir, "--" + flagConcurrency, "1"},
			expErrMsg: "open sst file fail",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			before := s.openFDs()
			cmd := tc.newCmd()
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if tc.expErrMsg != "" {
				s.Require().ErrorContains(err, tc.expErrMsg)
			} else {
				s.Require().NoError(err)
			}
			// a failed restore returns while its sorter goroutine may still be closing temp files
			s.Require().Eventually(func() bool { return s.openFDs() <= before }, 10*time.Second, 10*time.Millisecond, "snapshot files left open")
		})
	}
}

// openFDs counts this process's open file descriptors; a snapshot keeps its mmapped files open until closed.
func (s *SnapshotCmdsSuite) openFDs() int {
	dir, err := os.Open("/dev/fd")
	s.Require().NoError(err)
	defer dir.Close()
	// names only: os.ReadDir also stats each entry on macOS and fails if one closes meanwhile
	names, err := dir.Readdirnames(-1)
	s.Require().NoError(err)
	return len(names)
}
