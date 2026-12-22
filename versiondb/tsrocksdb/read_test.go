package tsrocksdb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb"
	"github.com/linxGnu/grocksdb"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

type ReadSuite struct {
	suite.Suite
	store Store
}

func TestReadSuite(t *testing.T) {
	suite.Run(t, new(ReadSuite))
}

func kv(key string, value []byte) versiondb.KVPair {
	return versiondb.KVPair{Key: []byte(key), Value: value}
}

func versionPtr(v int64) *int64 { return &v }

// SetupTest writes "c0" at version 0, deletes "b" and the tail "e", "f" at version 2, and fills the neighboring
// store keys "tes" and "test2", whose prefixes sort right before and after testStoreKey's.
func (s *ReadSuite) SetupTest() {
	store, err := NewStore(s.T().TempDir())
	s.Require().NoError(err)
	s.store = store
	t := s.T()
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	pair := func(storeKey, key string, value []byte) *types.StoreKVPair {
		return &types.StoreKVPair{StoreKey: storeKey, Key: []byte(key), Value: value, Delete: value == nil}
	}
	s.Require().NoError(store.PutAtVersion(0, []*types.StoreKVPair{pair(testStoreKey, "c0", []byte{9})}))
	s.Require().NoError(store.PutAtVersion(1, []*types.StoreKVPair{
		pair("tes", "z", []byte{0}),
		pair(testStoreKey, "a", []byte{1}),
		pair(testStoreKey, "b", []byte{2}),
		pair(testStoreKey, "c", []byte{}),
		pair(testStoreKey, "d", []byte{4}),
		pair(testStoreKey, "e", []byte{5}),
		pair(testStoreKey, "f", []byte{6}),
		pair("test2", "a", []byte{0}),
	}))
	s.Require().NoError(store.PutAtVersion(2, []*types.StoreKVPair{
		pair(testStoreKey, "a", []byte{11}),
		pair(testStoreKey, "b", nil),
		pair(testStoreKey, "e", nil),
		pair(testStoreKey, "f", nil),
	}))
}

func (s *ReadSuite) TestIterator() {
	live := []versiondb.KVPair{kv("a", []byte{11}), kv("c", []byte{}), kv("c0", []byte{9}), kv("d", []byte{4})}
	testCases := []struct {
		name            string
		start, end      []byte
		version         *int64
		skipVersionZero bool
		expected        []versiondb.KVPair
	}{
		{"all, latest", nil, nil, nil, false, live},
		{"all, version 2", nil, nil, versionPtr(2), false, live},
		{
			"all, version 1", nil, nil, versionPtr(1), false,
			[]versiondb.KVPair{
				kv("a", []byte{1}), kv("b", []byte{2}), kv("c", []byte{}), kv("c0", []byte{9}),
				kv("d", []byte{4}), kv("e", []byte{5}), kv("f", []byte{6}),
			},
		},
		{"start and end on deleted keys", []byte("b"), []byte("e"), nil, false, live[1:]},
		{"end on a live key", nil, []byte("d"), nil, false, live[:3]},
		{"start on a live key", []byte("c0"), nil, nil, false, live[2:]},
		{"start past the last live key", []byte("e"), nil, nil, false, nil},
		{"empty range", []byte("c"), []byte("c"), nil, false, nil},
		{"skip version zero", nil, nil, versionPtr(2), true, []versiondb.KVPair{live[0], live[1], live[3]}},
		{"skip version zero, bounded", []byte("c0"), []byte("e"), versionPtr(2), true, live[3:]},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.store.SetSkipVersionZero(tc.skipVersionZero)
			defer s.store.SetSkipVersionZero(false)

			it, err := s.store.IteratorAtVersion(testStoreKey, tc.start, tc.end, tc.version)
			s.Require().NoError(err)
			s.requireDomain(it, tc.start, tc.end)
			s.Require().Equal(tc.expected, versiondb.ConsumeIterator(s.T(), it))

			it, err = s.store.ReverseIteratorAtVersion(testStoreKey, tc.start, tc.end, tc.version)
			s.Require().NoError(err)
			s.requireDomain(it, tc.start, tc.end)
			var reversed []versiondb.KVPair
			for i := len(tc.expected) - 1; i >= 0; i-- {
				reversed = append(reversed, tc.expected[i])
			}
			s.Require().Equal(reversed, versiondb.ConsumeIterator(s.T(), it))
		})
	}
}

func (s *ReadSuite) TestIteratorRejectsEmptyKey() {
	testCases := []struct {
		name       string
		start, end []byte
	}{
		{"empty start", []byte{}, nil},
		{"empty end", nil, []byte{}},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			_, err := s.store.IteratorAtVersion(testStoreKey, tc.start, tc.end, nil)
			s.Require().ErrorIs(err, errKeyEmpty)
			_, err = s.store.ReverseIteratorAtVersion(testStoreKey, tc.start, tc.end, nil)
			s.Require().ErrorIs(err, errKeyEmpty)
		})
	}
}

func (s *ReadSuite) requireDomain(it versiondb.Iterator, start, end []byte) {
	domainStart, domainEnd := it.Domain()
	s.Require().Equal(start, domainStart)
	s.Require().Equal(end, domainEnd)
}

func (s *ReadSuite) TestIteratorResultsOutliveMoves() {
	it, err := s.store.IteratorAtVersion(testStoreKey, nil, nil, nil)
	s.Require().NoError(err)
	defer it.Close()

	var keys, values [][]byte
	for ; it.Valid(); it.Next() {
		s.Require().NotNil(it.Value(), "an empty value must not read as missing")
		keys = append(keys, it.Key())
		values = append(values, it.Value())
	}
	s.Require().Equal([][]byte{[]byte("a"), []byte("c"), []byte("c0"), []byte("d")}, keys)
	s.Require().Equal([][]byte{{11}, {}, {9}, {4}}, values)
	s.Require().NoError(it.Error())
}

type historyEntry struct {
	version int64
	pair    *iavl.KVPair
}

func (s *ReadSuite) TestIterateHistory() {
	write := func(key string, version int64, value []byte) historyEntry {
		return historyEntry{version, &iavl.KVPair{Key: []byte(key), Value: value}}
	}
	remove := func(key string, version int64) historyEntry {
		return historyEntry{version, &iavl.KVPair{Key: []byte(key), Delete: true}}
	}
	errStop := errors.New("stop")
	testCases := []struct {
		name                     string
		malleate                 func()
		startVersion, endVersion int64
		skipVersionZero          bool
		stopAfter                int
		expected                 []historyEntry
		expErr                   error
	}{
		{
			name:         "all versions",
			startVersion: 0, endVersion: 3,
			expected: []historyEntry{
				write("a", 2, []byte{11}), write("a", 1, []byte{1}), remove("b", 2), write("b", 1, []byte{2}),
				write("c", 1, []byte{}), write("c0", 0, []byte{9}), write("d", 1, []byte{4}),
				remove("e", 2), write("e", 1, []byte{5}), remove("f", 2), write("f", 1, []byte{6}),
			},
		},
		{
			name:         "versions outside the range are skipped",
			startVersion: 1, endVersion: 2,
			expected: []historyEntry{
				write("a", 1, []byte{1}), write("b", 1, []byte{2}), write("c", 1, []byte{}),
				write("d", 1, []byte{4}), write("e", 1, []byte{5}), write("f", 1, []byte{6}),
			},
		},
		{
			name:         "skip version zero",
			startVersion: 0, endVersion: 2, skipVersionZero: true,
			expected: []historyEntry{
				write("a", 1, []byte{1}), write("b", 1, []byte{2}), write("c", 1, []byte{}),
				write("d", 1, []byte{4}), write("e", 1, []byte{5}), write("f", 1, []byte{6}),
			},
		},
		{name: "skip version zero leaves nothing in a version zero range", startVersion: 0, endVersion: 1, skipVersionZero: true},
		{
			name: "a rewrite at the same version replaces the earlier entry",
			malleate: func() {
				s.Require().NoError(s.store.PutAtVersion(2, []*types.StoreKVPair{
					{StoreKey: testStoreKey, Key: []byte("a"), Value: []byte{12}},
					{StoreKey: testStoreKey, Key: []byte("b"), Value: []byte{22}},
					{StoreKey: testStoreKey, Key: []byte("d"), Delete: true},
				}))
				s.Require().NoError(s.store.PutAtVersion(2, []*types.StoreKVPair{
					{StoreKey: testStoreKey, Key: []byte("d"), Value: []byte{24}},
					{StoreKey: testStoreKey, Key: []byte("f"), Value: []byte{26}},
					{StoreKey: testStoreKey, Key: []byte("f"), Delete: true},
				}))
			},
			startVersion: 2, endVersion: 3,
			expected: []historyEntry{
				write("a", 2, []byte{12}), write("b", 2, []byte{22}), write("d", 2, []byte{24}), remove("e", 2), remove("f", 2),
			},
		},
		{
			name:         "callback error stops the iteration",
			startVersion: 0, endVersion: 3, stopAfter: 2,
			expected: []historyEntry{write("a", 2, []byte{11}), write("a", 1, []byte{1})},
			expErr:   errStop,
		},
		{
			name: "an entry type versiondb never writes is an error",
			malleate: func() {
				key, ts := prependStoreKey(testStoreKey, []byte("g")), binary.LittleEndian.AppendUint64(nil, 2)
				s.Require().NoError(s.store.db.SingleDeleteCFWithTS(defaultWriteOpts, s.store.cfHandle, key, ts))
			},
			startVersion: 2, endVersion: 3,
			expected: []historyEntry{write("a", 2, []byte{11}), remove("b", 2), remove("e", 2), remove("f", 2)},
			expErr:   errors.New("unexpected entry type 0x7, key: 67, store: " + testStoreKey),
		},
		{name: "empty range", startVersion: 2, endVersion: 2, expErr: errors.New("invalid version range [2, 2)")},
		{name: "negative start", startVersion: -1, endVersion: 2, expErr: errors.New("invalid version range [-1, 2)")},
	}
	for _, tc := range testCases {
		for _, flush := range []bool{false, true} {
			s.Run(fmt.Sprintf("%s, flush %t", tc.name, flush), func() {
				s.SetupTest()
				if tc.malleate != nil {
					tc.malleate()
				}
				if flush {
					s.Require().NoError(s.store.Flush())
				}
				s.Require().Equal(flush, s.store.db.GetPropertyCF("rocksdb.num-files-at-level0", s.store.cfHandle) != "0")
				s.store.SetSkipVersionZero(tc.skipVersionZero)

				var got []historyEntry
				err := s.store.IterateHistory(testStoreKey, tc.startVersion, tc.endVersion, func(version int64, pair *iavl.KVPair) error {
					got = append(got, historyEntry{version, pair})
					if len(got) == tc.stopAfter {
						return errStop
					}
					return nil
				})
				s.Require().Equal(tc.expected, got)
				if tc.expErr != nil {
					s.Require().EqualError(err, tc.expErr.Error())
					return
				}
				s.Require().NoError(err)
				s.Require().Equal(writesByScan(s.T(), s.store, testStoreKey, tc.startVersion, tc.endVersion), writesByVersion(got))
			})
		}
	}
}

// writesByScan finds each version's writes the slow way: a full read at that version, keeping entries written there.
func writesByScan(tb testing.TB, store Store, storeKey string, startVersion, endVersion int64) map[int64][]*iavl.KVPair {
	tb.Helper()
	writes := make(map[int64][]*iavl.KVPair)
	for version := startVersion; version < endVersion; version++ {
		it, err := store.IteratorAtVersion(storeKey, nil, nil, &version)
		require.NoError(tb, err)
		for ; it.Valid(); it.Next() {
			if binary.LittleEndian.Uint64(it.Timestamp()) == uint64(version) {
				writes[version] = append(writes[version], &iavl.KVPair{Key: it.Key(), Value: it.Value()})
			}
		}
		require.NoError(tb, it.Close())
	}
	return writes
}

func writesByVersion(entries []historyEntry) map[int64][]*iavl.KVPair {
	writes := make(map[int64][]*iavl.KVPair)
	for _, e := range entries {
		if !e.pair.Delete {
			writes[e.version] = append(writes[e.version], e.pair)
		}
	}
	return writes
}

func (s *ReadSuite) TestFeedChangeSet() {
	s.Require().NoError(s.store.FeedChangeSet(3, testStoreKey, &iavl.ChangeSet{Pairs: []*iavl.KVPair{
		{Key: []byte("a"), Value: []byte{31}},
		{Key: []byte("a2"), Value: []byte{32}},
		{Key: []byte("d"), Delete: true},
		{Key: []byte("g"), Value: []byte{33}},
	}}))

	it, err := s.store.IteratorAtVersion(testStoreKey, nil, nil, versionPtr(3))
	s.Require().NoError(err)
	s.Require().Equal([]versiondb.KVPair{
		kv("a", []byte{31}), kv("a2", []byte{32}), kv("c", []byte{}), kv("c0", []byte{9}), kv("g", []byte{33}),
	}, versiondb.ConsumeIterator(s.T(), it))
}

func (s *ReadSuite) TestGet() {
	testCases := []struct {
		name            string
		key             string
		version         *int64
		skipVersionZero bool
		expected        []byte
	}{
		{"latest", "a", nil, false, []byte{11}},
		{"older version", "a", versionPtr(1), false, []byte{1}},
		{"before first write", "a", versionPtr(0), false, nil},
		{"deleted", "b", versionPtr(2), false, nil},
		{"deleted, older version", "b", versionPtr(1), false, []byte{2}},
		{"empty value", "c", nil, false, []byte{}},
		{"missing", "x", nil, false, nil},
		{"neighbor store key not visible", "z", nil, false, nil},
		{"version zero", "c0", nil, false, []byte{9}},
		{"version zero skipped, latest", "c0", nil, true, nil},
		{"version zero skipped, versioned", "c0", versionPtr(2), true, nil},
		{"skip version zero keeps other versions", "a", versionPtr(1), true, []byte{1}},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.store.SetSkipVersionZero(tc.skipVersionZero)
			defer s.store.SetSkipVersionZero(false)

			value, err := s.store.GetAtVersion(testStoreKey, []byte(tc.key), tc.version)
			s.Require().NoError(err)
			s.Require().Equal(tc.expected, value)
			s.Require().Equal(tc.expected != nil, value != nil, "an empty value must not read as missing")

			has, err := s.store.HasAtVersion(testStoreKey, []byte(tc.key), tc.version)
			s.Require().NoError(err)
			s.Require().Equal(tc.expected != nil, has)
		})
	}
}

func (s *ReadSuite) TestStoreKeyEncoding() {
	s.Require().Equal("s/k:%s/", StorePrefixTpl, "the store key prefix is part of the on-disk format")
	testCases := []struct {
		storeKey string
		key      []byte
		expected string
	}{
		{"", nil, "s/k:/"},
		{"bank", nil, "s/k:bank/"},
		{"bank", []byte("key"), "s/k:bank/key"},
		{"evm", []byte{0, 0xff}, "s/k:evm/\x00\xff"},
	}
	for _, tc := range testCases {
		s.Run(tc.expected, func() {
			s.Require().Equal([]byte(tc.expected), prependStoreKey(tc.storeKey, tc.key))
			s.Require().Equal([]byte("x"+tc.expected), appendStoreKey([]byte("x"), tc.storeKey, tc.key))
		})
	}
}

// Without a block cache each data block is read into a buffer freed when the iterator leaves it,
// so a value that is not copied gets overwritten by the next block read.
func TestIterateHistoryCopiesValues(t *testing.T) {
	cfOpts := NewVersionDBOpts(false)
	bbto := grocksdb.NewDefaultBlockBasedTableOptions()
	bbto.SetNoBlockCache(true)
	cfOpts.SetBlockBasedTableFactory(bbto)
	bbto.Destroy()
	store, err := openStore(t.TempDir(), newDefaultDBOpts(), func(opts *grocksdb.Options, dir string, cfNames []string, _ []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
		return grocksdb.OpenDbColumnFamilies(opts, dir, cfNames, []*grocksdb.Options{opts, cfOpts})
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()); cfOpts.Destroy() })

	const n = 200
	pairs := make([]*types.StoreKVPair, n)
	for i := range pairs {
		pairs[i] = &types.StoreKVPair{StoreKey: testStoreKey, Key: fmt.Appendf(nil, "k%03d", i), Value: bytes.Repeat([]byte{byte(i)}, 1000)}
	}
	require.NoError(t, store.PutAtVersion(1, pairs))
	require.NoError(t, store.Flush())

	var got [][]byte
	require.NoError(t, store.IterateHistory(testStoreKey, 1, 2, func(_ int64, pair *iavl.KVPair) error {
		got = append(got, pair.Value)
		return nil
	}))
	require.Len(t, got, n)
	for i, value := range got {
		require.Equal(t, pairs[i].Value, value, "value %d", i)
	}
}
