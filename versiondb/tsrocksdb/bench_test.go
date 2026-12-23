package tsrocksdb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/cosmos/iavl"
	"github.com/crypto-org-chain/cronos-store/versiondb"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

const (
	benchStoreKey  = "bank"
	benchNumKeys   = 50_000
	benchVersions  = 10
	benchPerUpdate = 5_000
	benchBlockSize = 10_000
)

// benchKey mimics a 33-byte cosmos key: a type byte, a scattered 8-byte prefix, then a unique suffix.
func benchKey(i int) []byte {
	k := make([]byte, 33)
	k[0] = 0x02
	binary.BigEndian.PutUint64(k[1:], uint64(i)*2654435761)
	copy(k[9:], fmt.Sprintf("%024d", i))
	return k
}

func benchChangeSet(r *rand.Rand, storeKey string, keys func(j int) []byte, n int) []*types.StoreKVPair {
	cs := make([]*types.StoreKVPair, n)
	for j := range cs {
		val := make([]byte, 100)
		r.Read(val)
		cs[j] = &types.StoreKVPair{StoreKey: storeKey, Key: keys(j), Value: val}
	}
	slices.SortFunc(cs, func(a, b *types.StoreKVPair) int { return bytes.Compare(a.Key, b.Key) })
	return cs
}

func newBenchStore(b *testing.B) Store {
	b.Helper()
	store, err := NewStore(b.TempDir())
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	r := rand.New(rand.NewSource(1))
	require.NoError(b, store.PutAtVersion(1, benchChangeSet(r, benchStoreKey, benchKey, benchNumKeys)))
	for v := int64(2); v <= benchVersions; v++ {
		updated := r.Perm(benchNumKeys)
		cs := benchChangeSet(r, benchStoreKey, func(j int) []byte { return benchKey(updated[j]) }, benchPerUpdate)
		require.NoError(b, store.PutAtVersion(v, cs))
	}
	require.NoError(b, store.Flush())
	return store
}

func BenchmarkGet(b *testing.B) {
	store := newBenchStore(b)
	r := rand.New(rand.NewSource(2))
	keys := make([][]byte, 4096)
	for i := range keys {
		keys[i] = benchKey(r.Intn(benchNumKeys))
	}
	historical := int64(benchVersions / 2)

	for _, tc := range []struct {
		name            string
		version         *int64
		skipVersionZero bool
	}{
		{"latest", nil, false},
		{"historical", &historical, false},
		{"latest-skipVersionZero", nil, true},
	} {
		store.SetSkipVersionZero(tc.skipVersionZero)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				v, err := store.GetAtVersion(benchStoreKey, keys[i&4095], tc.version)
				if err != nil || v == nil {
					b.Fatal(err, "missing key")
				}
			}
		})
	}
	store.SetSkipVersionZero(false)

	b.Run("has", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ok, err := store.HasAtVersion(benchStoreKey, keys[i&4095], nil)
			if err != nil || !ok {
				b.Fatal(err, "missing key")
			}
		}
	})
}

func BenchmarkIterate1000(b *testing.B) {
	store := newBenchStore(b)
	start := []byte{0x02, 0, 0, 0x30} // benchKey spreads keys over byte 3
	for _, tc := range []struct {
		name    string
		newIter func() (versiondb.Iterator, error)
	}{
		{"forward", func() (versiondb.Iterator, error) {
			return store.IteratorAtVersion(benchStoreKey, start, nil, nil)
		}},
		{"reverse", func() (versiondb.Iterator, error) {
			return store.ReverseIteratorAtVersion(benchStoreKey, nil, start, nil)
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				it, err := tc.newIter()
				if err != nil {
					b.Fatal(err)
				}
				n := 0
				for ; it.Valid() && n < 1000; it.Next() {
					_ = it.Key()
					_ = it.Value()
					n++
				}
				if err := it.Close(); err != nil || n != 1000 {
					b.Fatal(err, n)
				}
			}
		})
	}
}

func BenchmarkIterateDeletedTail(b *testing.B) {
	store, err := NewStore(b.TempDir())
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	const live, deleted = 1000, 50_000
	r := rand.New(rand.NewSource(3))
	seqKey := func(j int) []byte { return binary.BigEndian.AppendUint64(nil, uint64(j)) }
	require.NoError(b, store.PutAtVersion(1, benchChangeSet(r, benchStoreKey, seqKey, live+deleted)))
	dels := make([]*types.StoreKVPair, deleted)
	for j := range dels {
		dels[j] = &types.StoreKVPair{StoreKey: benchStoreKey, Key: seqKey(live + j), Delete: true}
	}
	require.NoError(b, store.PutAtVersion(2, dels))
	require.NoError(b, store.Flush())

	end := seqKey(live)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		it, err := store.IteratorAtVersion(benchStoreKey, nil, end, nil)
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for ; it.Valid(); it.Next() {
			_ = it.Key()
			n++
		}
		if err := it.Close(); err != nil || n != live {
			b.Fatal(err, n)
		}
	}
}

func BenchmarkWriteBlock10k(b *testing.B) {
	r := rand.New(rand.NewSource(4))
	cs := benchChangeSet(r, benchStoreKey, func(int) []byte { return benchKey(r.Intn(1 << 30)) }, benchBlockSize)

	b.Run("PutAtVersion", func(b *testing.B) {
		store, err := NewStore(b.TempDir())
		require.NoError(b, err)
		defer store.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := store.PutAtVersion(int64(i+1), cs); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Import", func(b *testing.B) {
		store, err := NewStore(b.TempDir())
		require.NoError(b, err)
		defer store.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ch := make(chan versiondb.ImportEntry, 256)
			go func() {
				for _, p := range cs {
					ch <- versiondb.ImportEntry{StoreKey: p.StoreKey, Key: p.Key, Value: p.Value}
				}
				close(ch)
			}()
			if err := store.Import(int64(i+1), ch); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkWritesInRange(b *testing.B) {
	store := newBenchStore(b)
	for _, tc := range []struct {
		name    string
		collect func() map[int64][]*iavl.KVPair
	}{
		{"per-version-scan", func() map[int64][]*iavl.KVPair {
			return writesByScan(b, store, benchStoreKey, 1, benchVersions+1)
		}},
		{"history", func() map[int64][]*iavl.KVPair {
			var entries []historyEntry
			require.NoError(b, store.IterateHistory(benchStoreKey, 1, benchVersions+1, func(version int64, pair *iavl.KVPair) error {
				entries = append(entries, historyEntry{version, pair})
				return nil
			}))
			return writesByVersion(entries)
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if len(tc.collect()) != benchVersions {
					b.Fatal("missing versions")
				}
			}
		})
	}
}
