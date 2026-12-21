package client

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/linxGnu/grocksdb"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

func TestSorterItemEncoding(t *testing.T) {
	testCases := []struct {
		name    string
		version uint64
		pair    *iavl.KVPair
	}{
		{"default", 1, &iavl.KVPair{Delete: false, Key: []byte{1}, Value: []byte{1}}},
		{"delete", 1, &iavl.KVPair{Delete: true, Key: []byte{1}}},
		{"empty value", 1, &iavl.KVPair{Delete: false, Key: []byte{1}, Value: []byte{}}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			buf := encodeSorterItem(tc.version, tc.pair)
			ts, p := decodeSorterItem(buf)
			v := binary.LittleEndian.Uint64(ts)
			require.Equal(t, tc.version, v)
			require.Equal(t, tc.pair, &p)
		})
	}
}

func TestSorterItemCompare(t *testing.T) {
	testCases := []struct {
		name     string
		version1 uint64
		pair1    *iavl.KVPair
		version2 uint64
		pair2    *iavl.KVPair
		result   bool
	}{
		{"lesser", 1, &iavl.KVPair{Key: []byte{1}}, 2, &iavl.KVPair{Key: []byte{2}}, true},
		{"equal", 1, &iavl.KVPair{Key: []byte{1}}, 1, &iavl.KVPair{Key: []byte{1}}, false},
		{"greater", 1, &iavl.KVPair{Key: []byte{2}}, 2, &iavl.KVPair{Key: []byte{1}}, false},
		{"smaller version", 1, &iavl.KVPair{Key: []byte{1}}, 2, &iavl.KVPair{Key: []byte{1}}, false},
		{"bigger version", 2, &iavl.KVPair{Key: []byte{1}}, 1, &iavl.KVPair{Key: []byte{1}}, true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			bz1 := encodeSorterItem(tc.version1, tc.pair1)
			bz2 := encodeSorterItem(tc.version2, tc.pair2)
			require.Equal(t, tc.result, compareSorterItem(bz1, bz2))
		})
	}
}

type ConvertSingleStoreSuite struct {
	suite.Suite
}

func TestConvertSingleStoreSuite(t *testing.T) {
	suite.Run(t, new(ConvertSingleStoreSuite))
}

func (s *ConvertSingleStoreSuite) TestConvertSingleStore() {
	const store = "foo"
	// incompressible 40 KiB values flush a block per key version; FileSize lags queued blocks, so the split count varies
	values := make([][]byte, 2)
	for i := range values {
		values[i] = make([]byte, 40*1024)
		_, err := rand.Read(values[i])
		s.Require().NoError(err)
	}
	testCases := []struct {
		name        string
		keys        int
		sstFileSize uint64
		minFiles    int
		maxFiles    int
	}{
		{"no change sets write no file", 0, 1 << 30, 0, 0},
		{"small store fits one file", 3, 1 << 30, 1, 1},
		{"file size limit splits files", 64, 1, 2, 64},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			changeSetDir, sstDir := s.T().TempDir(), s.T().TempDir()
			if tc.keys > 0 {
				s.writeChangeSets(changeSetDir, store, tc.keys, values)
			}

			s.Require().NoError(convertSingleStore(store, changeSetDir, sstDir, tc.sstFileSize, 1<<20))

			files, err := filepath.Glob(filepath.Join(sstDir, "*"+SSTFileExtension))
			s.Require().NoError(err)
			s.Require().GreaterOrEqual(len(files), tc.minFiles)
			s.Require().LessOrEqual(len(files), tc.maxFiles)
			if tc.keys == 0 {
				return
			}

			db, cfHandle, err := tsrocksdb.OpenVersionDB(s.T().TempDir())
			s.Require().NoError(err)
			versionDB := tsrocksdb.NewStoreWithDB(db, cfHandle)
			defer versionDB.Close()
			ingestOpts := grocksdb.NewDefaultIngestExternalFileOptions()
			defer ingestOpts.Destroy()
			// splitting between versions of one key would make the files overlap and fail ingestion
			s.Require().NoError(db.IngestExternalFileCF(cfHandle, files, ingestOpts))
			for i := 0; i < tc.keys; i++ {
				for v, value := range values {
					version := int64(v + 1)
					got, err := versionDB.GetAtVersion(store, fmt.Appendf(nil, "k%d", i), &version)
					s.Require().NoError(err)
					s.Require().Equal(value, got)
				}
			}
		})
	}
}

func (s *ConvertSingleStoreSuite) writeChangeSets(changeSetDir, store string, keys int, values [][]byte) {
	storeDir := filepath.Join(changeSetDir, store)
	s.Require().NoError(os.MkdirAll(storeDir, os.ModePerm))
	fp, err := os.Create(filepath.Join(storeDir, "block-1"))
	s.Require().NoError(err)
	defer fp.Close()

	for v, value := range values {
		cs := &iavl.ChangeSet{}
		for i := 0; i < keys; i++ {
			cs.Pairs = append(cs.Pairs, &iavl.KVPair{Key: fmt.Appendf(nil, "k%d", i), Value: value})
		}
		s.Require().NoError(WriteChangeSet(fp, int64(v+1), cs))
	}
}
