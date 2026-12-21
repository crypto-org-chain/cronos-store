package tsrocksdb

import (
	"testing"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb"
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

func (s *ReadSuite) TestFeedChangeSet() {
	s.Require().NoError(s.store.FeedChangeSet(3, testStoreKey, &iavl.ChangeSet{Pairs: []*iavl.KVPair{
		{Key: []byte("a"), Value: []byte{31}},
		{Key: []byte("a-longer-key"), Value: []byte{32}},
		{Key: []byte("d"), Delete: true},
		{Key: []byte("g"), Value: []byte{33}},
	}}))

	it, err := s.store.IteratorAtVersion(testStoreKey, nil, nil, versionPtr(3))
	s.Require().NoError(err)
	s.Require().Equal([]versiondb.KVPair{
		kv("a", []byte{31}), kv("a-longer-key", []byte{32}), kv("c", []byte{}), kv("c0", []byte{9}), kv("g", []byte{33}),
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
