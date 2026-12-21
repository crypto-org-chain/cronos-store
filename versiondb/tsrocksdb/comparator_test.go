package tsrocksdb

import (
	"cmp"
	"encoding/binary"
	"math"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/linxGnu/grocksdb"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

type ComparatorSuite struct {
	suite.Suite
}

func TestComparatorSuite(t *testing.T) {
	suite.Run(t, new(ComparatorSuite))
}

func tsBytes(ts uint64) []byte {
	return binary.LittleEndian.AppendUint64(nil, ts)
}

func tsKey(key string, ts uint64) []byte {
	return append([]byte(key), tsBytes(ts)...)
}

func sign(v int) int { return cmp.Compare(v, 0) }

func (s *ComparatorSuite) TestVersionDBOptsOwnNativeComparator() {
	for _, sstFileWriter := range []bool{false, true} {
		before := liveNativeComparators()
		opts := NewVersionDBOpts(sstFileWriter)
		s.Require().Equal(before+1, liveNativeComparators(), "not created, sstFileWriter=%v", sstFileWriter)
		opts.Destroy()
		s.Require().Equal(before, liveNativeComparators(), "not owned by opts, sstFileWriter=%v", sstFileWriter)
	}
}

// Renaming breaks opening existing databases and the ldb/sst_dump tools.
func (s *ComparatorSuite) TestComparatorName() {
	s.Require().Equal("leveldb.BytewiseComparator.u64ts", tsComparatorName)
	goCmp := CreateTSComparator()
	defer goCmp.Destroy()
	s.Require().Equal(tsComparatorName, goCmp.Name())
}

func (s *ComparatorSuite) TestCompareTS() {
	testCases := []struct {
		name     string
		a, b     []byte
		expected int
	}{
		{"equal", tsBytes(7), tsBytes(7), 0},
		{"smaller", tsBytes(1), tsBytes(2), -1},
		{"little endian low byte carry", tsBytes(256), tsBytes(255), 1},
		{"little endian high byte", tsBytes(1 << 56), tsBytes(1), 1},
		{"unsigned max", tsBytes(math.MaxUint64), tsBytes(0), 1},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.Require().Equal(tc.expected, sign(compareTS(tc.a, tc.b)), "go")
			s.Require().Equal(tc.expected, sign(nativeCompareTS(tc.a, tc.b)), "native")
		})
	}
	// Go only: the native comparator never receives nil from rocksdb and does not handle it.
	for _, tc := range []struct {
		name     string
		a, b     []byte
		expected int
	}{
		{"both nil", nil, nil, 0},
		{"set after nil", tsBytes(0), nil, 1},
		{"nil before set", nil, tsBytes(0), -1},
	} {
		s.Run(tc.name, func() {
			s.Require().Equal(tc.expected, sign(compareTS(tc.a, tc.b)))
		})
	}
}

func (s *ComparatorSuite) TestCompareWithoutTS() {
	testCases := []struct {
		name     string
		a        []byte
		aHasTS   bool
		b        []byte
		bHasTS   bool
		expected int
	}{
		{"equal without ts", []byte("abc"), false, []byte("abc"), false, 0},
		{"prefix sorts first", []byte("ab"), false, []byte("abc"), false, -1},
		{"bytes are unsigned", []byte{0x7f}, false, []byte{0x80}, false, -1},
		{"nil equals empty", nil, false, []byte{}, false, 0},
		{"ts ignored on both", tsKey("a", 1), true, tsKey("a", 9), true, 0},
		{"ts stripped on one side", tsKey("a", 5), true, []byte("a"), false, 0},
		{"stripped key shorter", tsKey("a", 5), true, []byte("ab"), false, -1},
		{"ts bytes compared when not flagged", tsKey("a", 5), false, []byte("a"), false, 1},
		{"ts only key is empty", tsBytes(3), true, []byte{}, false, 0},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.Require().Equal(tc.expected, sign(compareWithoutTS(tc.a, tc.aHasTS, tc.b, tc.bHasTS)), "go")
			s.Require().Equal(tc.expected, sign(nativeCompareWithoutTS(tc.a, tc.aHasTS, tc.b, tc.bHasTS)), "native")
		})
	}
}

func (s *ComparatorSuite) TestCompare() {
	testCases := []struct {
		name     string
		a, b     []byte
		expected int
	}{
		{"equal", tsKey("a", 1), tsKey("a", 1), 0},
		{"newer version first", tsKey("a", 2), tsKey("a", 1), -1},
		{"newer version first across byte carry", tsKey("a", 256), tsKey("a", 255), -1},
		{"key order before version", tsKey("a", 1), tsKey("b", 9), -1},
		{"prefix key first", tsKey("a", 1), tsKey("a\x00", 9), -1},
		{"empty key first", tsKey("", 0), tsKey("\x00", math.MaxUint64), -1},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.Require().Equal(tc.expected, sign(compare(tc.a, tc.b)), "go")
			s.Require().Equal(tc.expected, sign(nativeCompare(tc.a, tc.b)), "native")
		})
	}
}

func (s *ComparatorSuite) TestRandomPairsMatchGo() {
	r := rand.New(rand.NewSource(1))
	keys := make([][]byte, 400)
	for i := range keys {
		keys[i] = append(randomKey(r), tsBytes(randomTS(r))...)
	}
	for _, a := range keys {
		for _, b := range keys {
			s.Require().Equal(sign(compare(a, b)), sign(nativeCompare(a, b)), "compare %x %x", a, b)
			aHasTS, bHasTS := r.Intn(2) == 0, r.Intn(2) == 0
			s.Require().Equal(
				sign(compareWithoutTS(a, aHasTS, b, bHasTS)),
				sign(nativeCompareWithoutTS(a, aHasTS, b, bHasTS)),
				"compareWithoutTS %x %v %x %v", a, aHasTS, b, bHasTS,
			)
		}
	}
}

func (s *ComparatorSuite) TestOnDiskCompat() {
	const (
		storeKey = "compat"
		poolSize = 2000
	)
	versions := []int64{1, 2, 255, 256, 257, 65535, 65536, 1<<32 - 1, 1 << 32, 1<<40 + 3}
	r := rand.New(rand.NewSource(2))
	pool := make([][]byte, poolSize)
	for i := range pool {
		pool[i] = randomKey(r)
	}
	write := func(store Store, vs []int64) {
		for _, v := range vs {
			fullPool := v == versions[0]
			keys := pool
			if !fullPool {
				keys = make([][]byte, 300)
				for i := range keys {
					keys[i] = pool[r.Intn(poolSize)]
				}
			}
			cs := make([]*types.StoreKVPair, len(keys))
			for i, key := range keys {
				cs[i] = &types.StoreKVPair{StoreKey: storeKey, Key: key, Value: []byte{byte(v), byte(i)}, Delete: !fullPool && r.Intn(5) == 0}
			}
			s.Require().NoError(store.PutAtVersion(v, cs))
			s.Require().NoError(store.Flush())
		}
	}

	goVersions, nativeVersions := versions[:6], versions[6:]
	dir := s.T().TempDir()
	db, cf, closeDB := openWithComparator(s.T(), dir, false)
	write(NewStoreWithDB(db, cf), goVersions)
	written := s.dump(db, cf, storeKey, pool, versions)
	closeDB()

	db, cf, closeDB = openWithComparator(s.T(), dir, true)
	s.Require().Equal(written, s.dump(db, cf, storeKey, pool, versions), "native reading go-written files")
	write(NewStoreWithDB(db, cf), nativeVersions)
	db.CompactRangeCF(cf, grocksdb.Range{})
	written = s.dump(db, cf, storeKey, pool, versions)
	closeDB()

	db, cf, _ = openWithComparator(s.T(), dir, false)
	s.Require().Equal(written, s.dump(db, cf, storeKey, pool, versions), "go reading native-written files")
}

func (s *ComparatorSuite) TestSSTWriterCompat() {
	testCases := []struct {
		name         string
		nativeWriter bool
		nativeDB     bool
	}{
		{"native writer, go db", true, false},
		{"go writer, native db", false, true},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			r := rand.New(rand.NewSource(3))
			keys := make([][]byte, 3000)
			for i := range keys {
				keys[i] = append(randomKey(r), tsBytes(randomTS(r))...)
			}
			slices.SortFunc(keys, compare)
			keys = slices.CompactFunc(keys, func(a, b []byte) bool { return compare(a, b) == 0 })

			writerOpts := NewVersionDBOpts(true)
			defer writerOpts.Destroy()
			setComparator(writerOpts, tc.nativeWriter)
			envOpts := grocksdb.NewDefaultEnvOptions()
			defer envOpts.Destroy()
			writer := grocksdb.NewSSTFileWriter(envOpts, writerOpts)
			defer writer.Destroy()
			dir := s.T().TempDir()
			sstPath := filepath.Join(dir, "compat.sst")
			s.Require().NoError(writer.Open(sstPath))
			var expected []string
			for i, key := range keys {
				userKey, ts := key[:len(key)-TimestampSize], key[len(key)-TimestampSize:]
				value := []byte{byte(i)}
				if i%7 == 0 {
					s.Require().NoError(writer.DeleteWithTS(userKey, ts), "key %x", key)
				} else {
					s.Require().NoError(writer.PutWithTS(userKey, ts, value), "key %x", key)
				}
				expected = append(expected, string(key))
			}
			s.Require().NoError(writer.Finish())

			db, cf, _ := openWithComparator(s.T(), filepath.Join(dir, "db"), tc.nativeDB)
			ingestOpts := grocksdb.NewDefaultIngestExternalFileOptions()
			defer ingestOpts.Destroy()
			s.Require().NoError(db.IngestExternalFileCF(cf, []string{sstPath}, ingestOpts))

			readOpts := newTSReadOptions(nil)
			defer readOpts.Destroy()
			readOpts.SetIterStartTimestamp(tsBytes(0))
			it := db.NewIteratorCF(readOpts, cf)
			defer it.Close()
			var got []string
			for it.SeekToFirst(); it.Valid(); it.Next() {
				// with iter_start_ts set, keys are internal keys (key | ts | seq and type)
				key := moveSliceToBytes(it.Key())
				got = append(got, string(key[:len(key)-8]))
			}
			s.Require().NoError(it.Err())
			s.Require().Equal(expected, got)
		})
	}
}

// openWithComparator closes the db and frees its options when the test ends, even if it fails; closeDB closes the db earlier.
func openWithComparator(tb testing.TB, dir string, native bool) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, func()) {
	tb.Helper()
	opts := grocksdb.NewDefaultOptions()
	opts.SetCreateIfMissing(true)
	opts.SetCreateIfMissingColumnFamilies(true)
	cfOpts := NewVersionDBOpts(false)
	setComparator(cfOpts, native)
	db, cfs, err := grocksdb.OpenDbColumnFamilies(
		opts, dir, []string{defaultCFName, VersionDBCFName}, []*grocksdb.Options{opts, cfOpts},
	)
	if err != nil {
		cfOpts.Destroy()
		opts.Destroy()
		tb.Fatal(err)
	}
	closed := false
	closeDB := func() {
		if closed {
			return
		}
		closed = true
		cfs[1].Destroy()
		db.Close()
	}
	tb.Cleanup(func() {
		closeDB()
		cfOpts.Destroy()
		opts.Destroy()
	})
	return db, cfs[1], closeDB
}

// setComparator is explicit for both kinds so the native side is tested whichever one NewVersionDBOpts installs.
func setComparator(opts *grocksdb.Options, native bool) {
	if native {
		opts.SetNativeComparator(newNativeTSComparator())
	} else {
		opts.SetComparator(CreateTSComparator())
	}
}

// dump records what a reader can observe: internal keys (key | ts | seq and type) and per-version store reads.
func (s *ComparatorSuite) dump(db *grocksdb.DB, cf *grocksdb.ColumnFamilyHandle, storeKey string, pool [][]byte, versions []int64) []string {
	var out []string
	readOpts := newTSReadOptions(nil)
	defer readOpts.Destroy()
	readOpts.SetIterStartTimestamp(tsBytes(0))
	it := db.NewIteratorCF(readOpts, cf)
	defer it.Close()
	for it.SeekToFirst(); it.Valid(); it.Next() {
		out = append(out, "raw "+string(moveSliceToBytes(it.Key()))+" "+string(moveSliceToBytes(it.Value())))
	}
	s.Require().NoError(it.Err())

	store := NewStoreWithDB(db, cf)
	for _, v := range append([]*int64{nil}, ptrs(versions)...) {
		for _, reverse := range []bool{false, true} {
			iter, err := store.iteratorAtVersion(storeKey, nil, nil, v, reverse)
			s.Require().NoError(err)
			for ; iter.Valid(); iter.Next() {
				out = append(out, "iter "+string(iter.Key())+" "+string(iter.Value()))
			}
			s.Require().NoError(iter.Close())
		}
		for _, key := range pool {
			value, err := store.GetAtVersion(storeKey, key, v)
			s.Require().NoError(err)
			out = append(out, "get "+string(key)+" "+string(value))
		}
	}
	return out
}

func ptrs(versions []int64) []*int64 {
	out := make([]*int64, len(versions))
	for i := range versions {
		out[i] = &versions[i]
	}
	return out
}

// randomKey draws from a tiny alphabet so keys often share prefixes and straddle the signed byte boundary.
func randomKey(r *rand.Rand) []byte {
	alphabet := []byte{0x00, 0x01, 'a', 0x7f, 0x80, 0xff}
	key := make([]byte, 1+r.Intn(12))
	for i := range key {
		key[i] = alphabet[r.Intn(len(alphabet))]
	}
	return key
}

func randomTS(r *rand.Rand) uint64 {
	edges := []uint64{0, 1, 255, 256, 1 << 32, 1 << 56, math.MaxUint64}
	if r.Intn(2) == 0 {
		return edges[r.Intn(len(edges))]
	}
	return r.Uint64() >> uint(r.Intn(64))
}
