package client

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/stretchr/testify/suite"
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
		expLatest     int64
		expFileKept   bool
	}{
		{name: "copies sst files by default", expFileKept: true},
		{name: "moves sst files", args: []string{"--" + flagMoveFiles}},
		{name: "sets the latest version on a fresh db", args: []string{"--" + flagMaximumVersion, "5"}, expLatest: 5, expFileKept: true},
		{name: "raises the latest version", latestVersion: 3, args: []string{"--" + flagMaximumVersion, "5"}, expLatest: 5, expFileKept: true},
		{name: "keeps a higher latest version", latestVersion: 3, args: []string{"--" + flagMaximumVersion, "2"}, expLatest: 3, expFileKept: true},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			dir := s.T().TempDir()
			store, err := tsrocksdb.NewStore(dir)
			s.Require().NoError(err)
			if tc.latestVersion > 0 {
				s.Require().NoError(store.SetLatestVersion(tc.latestVersion))
			}
			s.Require().NoError(store.Close())

			sstFile := s.buildSST()
			cmd := IngestVersionDBSSTCmd()
			cmd.SetArgs(append(append([]string{dir}, tc.args...), sstFile))
			s.Require().NoError(cmd.Execute())

			// reopening proves the command released the db lock
			store, err = tsrocksdb.NewStore(dir)
			s.Require().NoError(err)
			defer store.Close()
			latest, err := store.GetLatestVersion()
			s.Require().NoError(err)
			s.Require().Equal(tc.expLatest, latest)
			version := int64(1)
			value, err := store.GetAtVersion(testStoreKey, []byte("key"), &version)
			s.Require().NoError(err)
			s.Require().Equal([]byte("value"), value)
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
	writeStoreChangeSet(s.T(), changeSetDir, testStoreKey, []int64{1})
	s.Require().NoError(convertSingleStore(testStoreKey, changeSetDir, sstDir, 1<<30, 1<<20))
	files, err := filepath.Glob(filepath.Join(sstDir, "*"+SSTFileExtension))
	s.Require().NoError(err)
	s.Require().Len(files, 1)
	return files[0]
}
