package client

import (
	"bufio"
	"os"
	"path/filepath"
	"testing"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

type DumpVersionDBSuite struct {
	suite.Suite
}

func TestDumpVersionDBSuite(t *testing.T) {
	suite.Run(t, new(DumpVersionDBSuite))
}

func (s *DumpVersionDBSuite) TestDumpVersionChangeSet() {
	store, err := tsrocksdb.NewStore(s.T().TempDir())
	s.Require().NoError(err)
	defer store.Close()
	s.Require().NoError(store.PutAtVersion(1, []*types.StoreKVPair{
		{StoreKey: testStoreKey, Key: []byte("k0"), Value: []byte("v1")},
		{StoreKey: testStoreKey, Key: []byte("k1"), Value: []byte("v1")},
	}))
	s.Require().NoError(store.PutAtVersion(2, []*types.StoreKVPair{
		{StoreKey: testStoreKey, Key: []byte("k1"), Value: []byte("v2")},
		{StoreKey: testStoreKey, Key: []byte("k2"), Value: []byte("v2")},
	}))

	testCases := []struct {
		name     string
		version  int64
		expPairs []*iavl.KVPair
	}{
		{"first version", 1, []*iavl.KVPair{
			{Key: []byte("k0"), Value: []byte("v1")},
			{Key: []byte("k1"), Value: []byte("v1")},
		}},
		{"skips keys last written at an older version", 2, []*iavl.KVPair{
			{Key: []byte("k1"), Value: []byte("v2")},
			{Key: []byte("k2"), Value: []byte("v2")},
		}},
		{"version without writes", 3, nil},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			pairs, err := versionPairs(store, testStoreKey, tc.version)
			s.Require().NoError(err)
			s.Require().Equal(tc.expPairs, pairs)

			name := filepath.Join(s.T().TempDir(), "changeset")
			s.Require().NoError(writeChangeSetFile(name, tc.version, &iavl.ChangeSet{Pairs: pairs}))
			fp, err := os.Open(name)
			s.Require().NoError(err)
			defer fp.Close()
			version, _, changeSet, err := ReadChangeSet(bufio.NewReader(fp), true)
			s.Require().NoError(err)
			s.Require().Equal(tc.version, version)
			s.Require().Equal(tc.expPairs, changeSet.Pairs)
		})
	}

	s.Run("unwritable file", func() {
		err := writeChangeSetFile(filepath.Join(s.T().TempDir(), "missing", "changeset"), 1, &iavl.ChangeSet{})
		s.Require().ErrorIs(err, os.ErrNotExist)
	})
}
