package client

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

const (
	testOtherStoreKey         = "staking"
	errMsgInvalidVersionRange = "invalid version range"
)

type DumpVersionDBChangeSetCmdSuite struct {
	suite.Suite
}

func TestDumpVersionDBChangeSetCmdSuite(t *testing.T) {
	suite.Run(t, new(DumpVersionDBChangeSetCmdSuite))
}

func (s *DumpVersionDBChangeSetCmdSuite) TestDumpVersionDBChangeSetCmd() {
	changeSets := map[int64][]*types.StoreKVPair{
		1: {{StoreKey: testStoreKey, Key: []byte("a"), Value: []byte("a1")}},
		2: {
			{StoreKey: testStoreKey, Key: []byte("b"), Value: []byte("b2")},
			{StoreKey: testOtherStoreKey, Key: []byte("x"), Value: []byte("x2")},
		},
		3: {{StoreKey: testStoreKey, Key: []byte("a"), Value: []byte("a3")}},
	}
	populate := func(dir string) {
		store, err := tsrocksdb.NewStore(dir)
		s.Require().NoError(err)
		for version := int64(1); version <= 3; version++ {
			s.Require().NoError(store.PutAtVersion(version, changeSets[version]))
		}
		s.Require().NoError(store.Close())
	}
	expDumps := map[string]map[int64][]*iavl.KVPair{
		testStoreKey: {
			1: {{Key: []byte("a"), Value: []byte("a1")}},
			2: {{Key: []byte("b"), Value: []byte("b2")}},
			3: {{Key: []byte("a"), Value: []byte("a3")}},
		},
		testOtherStoreKey: {
			1: nil,
			2: {{Key: []byte("x"), Value: []byte("x2")}},
			3: nil,
		},
	}

	testCases := []struct {
		name        string
		malleate    func(dir string)
		args        []string
		expVersions []int64
		expOutput   string
		expErrMsg   string
	}{
		{
			name:        "end defaults to the latest version",
			malleate:    populate,
			args:        []string{"--" + flagStartVersion, "1"},
			expVersions: []int64{1, 2, 3},
			expOutput:   "end version not specified, default to latest version + 1, 4\n",
		},
		{
			name:      "start version is required",
			malleate:  populate,
			expErrMsg: `required flag(s) "` + flagStartVersion + `" not set`,
		},
		{
			name:        "explicit range is end-exclusive",
			malleate:    populate,
			args:        []string{"--" + flagStartVersion, "2", "--" + flagEndVersion, "3"},
			expVersions: []int64{2},
		},
		{
			name:      "empty range",
			malleate:  populate,
			args:      []string{"--" + flagStartVersion, "3", "--" + flagEndVersion, "3"},
			expErrMsg: errMsgInvalidVersionRange,
		},
		{
			name:      "negative start version is rejected before opening the db",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "-1"},
			expErrMsg: "invalid start version: -1",
		},
		{
			name:      "negative end version is rejected before opening the db",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "1", "--" + flagEndVersion, "-1"},
			expErrMsg: "invalid end version: -1",
		},
		{
			name:      "missing db is not created",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "1"},
			expErrMsg: "IO error",
		},
		{
			name:      "start beyond the latest version",
			malleate:  populate,
			args:      []string{"--" + flagStartVersion, "5"},
			expErrMsg: errMsgInvalidVersionRange,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			dir := filepath.Join(s.T().TempDir(), "versiondb")
			outDir := filepath.Join(s.T().TempDir(), "out")

			tc.malleate(dir)
			_, statErr := os.Stat(dir)
			dbExisted := statErr == nil

			var out bytes.Buffer
			cmd := DumpVersionDBChangeSetCmd([]string{testStoreKey, testOtherStoreKey})
			cmd.SetOut(&out)
			cmd.SetArgs(append([]string{dir, outDir}, tc.args...))
			err := cmd.Execute()
			if tc.expErrMsg != "" {
				s.Require().ErrorContains(err, tc.expErrMsg)
				s.Require().NoDirExists(outDir)
				_, statErr := os.Stat(dir)
				s.Require().Equal(dbExisted, statErr == nil, "source db must not be created")
				return
			}
			s.Require().NoError(err)

			var expOut strings.Builder
			expOut.WriteString(tc.expOutput)
			var expFiles []string
			for _, storeKey := range []string{testStoreKey, testOtherStoreKey} {
				for _, version := range tc.expVersions {
					name := fmt.Sprintf("%s-%d", storeKey, version)
					expFiles = append(expFiles, name)
					fmt.Fprintf(&expOut, "begin dumping versiondb changeset %s at version %d\n", storeKey, version)
					fmt.Fprintf(&expOut, "finish dumping versiondb changeset %s at version %d\n", storeKey, version)
					s.Require().Equal(
						map[int64][]*iavl.KVPair{version: expDumps[storeKey][version]},
						s.readDump(filepath.Join(outDir, name)),
						name,
					)
				}
			}
			s.Require().ElementsMatch(expFiles, s.listFiles(outDir))
			s.Require().Equal(expOut.String(), out.String())
		})
	}
}

func (s *DumpVersionDBChangeSetCmdSuite) readDump(file string) map[int64][]*iavl.KVPair {
	dump := make(map[int64][]*iavl.KVPair)
	s.Require().NoError(withChangeSetFile(file, func(reader Reader) error {
		_, err := IterateChangeSets(reader, func(version int64, changeSet *iavl.ChangeSet) (bool, error) {
			dump[version] = changeSet.Pairs
			return true, nil
		})
		return err
	}))
	return dump
}

func (s *DumpVersionDBChangeSetCmdSuite) listFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	s.Require().NoError(err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
