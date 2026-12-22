package client

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

type FixDataCmdSuite struct {
	suite.Suite
}

func TestFixDataCmdSuite(t *testing.T) {
	suite.Run(t, new(FixDataCmdSuite))
}

func (s *FixDataCmdSuite) TestFixDataCmd() {
	key := []byte("hello")
	var wrongTs [8]byte
	binary.LittleEndian.PutUint64(wrongTs[:], 100)
	// the rocksdb upgrade bug wrote the timestamp into the key at version 0
	populate := func(dir string) {
		store, err := tsrocksdb.NewStore(dir)
		s.Require().NoError(err)
		s.Require().NoError(store.PutAtVersion(0, []*types.StoreKVPair{
			{StoreKey: testStoreKey, Key: slices.Concat(key, wrongTs[:]), Value: []byte("v")},
		}))
		s.Require().NoError(store.Close())
	}

	testCases := []struct {
		name      string
		malleate  func(dir string)
		args      []string
		stores    []string
		expValue  []byte
		expErrMsg string
	}{
		{
			name:     "fix rewrites the wrong data",
			malleate: populate,
			expValue: []byte("v"),
		},
		{
			name:     "dry run leaves the wrong data",
			malleate: populate,
			args:     []string{"--" + FlagDryRun},
		},
		{
			name:      "dry run does not create a missing db",
			malleate:  func(string) {},
			args:      []string{"--" + FlagDryRun},
			expErrMsg: "IO error",
		},
		{
			name:      "empty store list is rejected before the db is created",
			malleate:  func(string) {},
			stores:    []string{},
			expErrMsg: errMsgNoStores,
		},
		{
			name:      "blank store name is rejected instead of falling back to defaults",
			malleate:  func(string) {},
			args:      []string{"--" + FlagStore, " "},
			expErrMsg: errMsgInvalidStoreName,
		},
		{
			name:      "space-padded store name is rejected",
			malleate:  func(string) {},
			args:      []string{"--" + FlagStore, " " + testStoreKey},
			expErrMsg: errMsgInvalidStoreName,
		},
		{
			name:      "space-separated store list in one flag is rejected",
			malleate:  func(string) {},
			args:      []string{"--" + FlagStore, testStoreKey + " " + testOtherStoreKey},
			expErrMsg: errMsgInvalidStoreName,
		},
		{
			name:      "blank store name next to a valid one is rejected",
			malleate:  func(string) {},
			args:      []string{"--" + FlagStore, testStoreKey, "--" + FlagStore, ""},
			expErrMsg: errMsgInvalidStoreName,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			dir := filepath.Join(s.T().TempDir(), "versiondb")
			tc.malleate(dir)

			stores := []string{testStoreKey}
			if tc.stores != nil {
				stores = tc.stores
			}
			cmd := FixDataCmd(stores)
			cmd.SetArgs(append([]string{dir}, tc.args...))
			err := cmd.Execute()
			if tc.expErrMsg != "" {
				s.Require().ErrorContains(err, tc.expErrMsg)
				_, statErr := os.Stat(dir)
				s.Require().ErrorIs(statErr, os.ErrNotExist)
				return
			}
			s.Require().NoError(err)

			// reopening for writes also checks the command released the db lock
			store, err := tsrocksdb.NewStore(dir)
			s.Require().NoError(err)
			defer store.Close()
			version := int64(100)
			value, err := store.GetAtVersion(testStoreKey, key, &version)
			s.Require().NoError(err)
			s.Require().Equal(tc.expValue, value)
		})
	}
}
