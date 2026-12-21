package client

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

type IngestVersionDBSSTCmdSuite struct {
	suite.Suite
}

func TestIngestVersionDBSSTCmdSuite(t *testing.T) {
	suite.Run(t, new(IngestVersionDBSSTCmdSuite))
}

func (s *IngestVersionDBSSTCmdSuite) TestIngestVersionDBSSTCmd() {
	testCases := []struct {
		name          string
		latestVersion int64
		args          []string
		ingest        bool
		expLatest     int64
		expFileKept   bool
	}{
		{"copies sst files by default", 0, nil, true, 0, true},
		{"moves sst files", 0, []string{"--" + flagMoveFiles}, true, 0, false},
		{"raises the latest version", 3, []string{"--" + flagMaximumVersion, "5"}, false, 5, false},
		{"keeps a higher latest version", 3, []string{"--" + flagMaximumVersion, "2"}, false, 3, false},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			dir := s.T().TempDir()
			store, err := tsrocksdb.NewStore(dir)
			s.Require().NoError(err)
			if tc.latestVersion > 0 {
				s.Require().NoError(store.PutAtVersion(tc.latestVersion, []*types.StoreKVPair{}))
			}
			s.Require().NoError(store.Close())

			args := append([]string{dir}, tc.args...)
			var sstFile string
			if tc.ingest {
				sstFile = s.buildSST()
				args = append(args, sstFile)
			}
			cmd := IngestVersionDBSSTCmd()
			cmd.SetArgs(args)
			s.Require().NoError(cmd.Execute())

			// reopening proves the command released the db lock
			store, err = tsrocksdb.NewStore(dir)
			s.Require().NoError(err)
			defer store.Close()
			latest, err := store.GetLatestVersion()
			s.Require().NoError(err)
			s.Require().Equal(tc.expLatest, latest)
			if !tc.ingest {
				return
			}
			version := int64(1)
			value, err := store.GetAtVersion(testStoreKey, []byte("k1"), &version)
			s.Require().NoError(err)
			s.Require().Equal([]byte("v1"), value)
			_, err = os.Stat(sstFile)
			if tc.expFileKept {
				s.Require().NoError(err)
			} else {
				s.Require().ErrorIs(err, os.ErrNotExist)
			}
		})
	}
}

func (s *IngestVersionDBSSTCmdSuite) buildSST() string {
	changeSetDir, sstDir := s.T().TempDir(), s.T().TempDir()
	storeDir := filepath.Join(changeSetDir, testStoreKey)
	s.Require().NoError(os.MkdirAll(storeDir, os.ModePerm))
	s.Require().NoError(writeChangeSetFile(filepath.Join(storeDir, "block-1"), 1, &iavl.ChangeSet{
		Pairs: []*iavl.KVPair{{Key: []byte("k1"), Value: []byte("v1")}},
	}))
	s.Require().NoError(convertSingleStore(testStoreKey, changeSetDir, sstDir, 1<<30, 1<<20))
	files, err := filepath.Glob(filepath.Join(sstDir, "*"+SSTFileExtension))
	s.Require().NoError(err)
	s.Require().Len(files, 1)
	return files[0]
}
