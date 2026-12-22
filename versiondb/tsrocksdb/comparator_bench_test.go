package tsrocksdb

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

func BenchmarkComparator(b *testing.B) {
	for _, tc := range []struct {
		name   string
		native bool
	}{{"go", false}, {"native", true}} {
		b.Run(tc.name, func(b *testing.B) {
			db, cf, _ := openWithComparator(b, b.TempDir(), tc.native)
			store := NewStoreWithDB(db, cf)

			r := rand.New(rand.NewSource(1))
			keys := make([][]byte, 10000)
			for i := range keys {
				keys[i] = fmt.Appendf(nil, "key-%08d", r.Intn(1<<30))
			}
			for v := int64(1); v <= 20; v++ {
				cs := make([]*types.StoreKVPair, 0, 1000)
				for range 1000 {
					cs = append(cs, &types.StoreKVPair{StoreKey: "s", Key: keys[r.Intn(len(keys))], Value: []byte("value")})
				}
				if err := store.PutAtVersion(v, cs); err != nil {
					b.Fatal(err)
				}
			}
			if err := store.Flush(); err != nil {
				b.Fatal(err)
			}

			ver := int64(15)
			b.Run("Get", func(b *testing.B) {
				for i := 0; b.Loop(); i++ {
					if _, err := store.GetAtVersion("s", keys[i%len(keys)], &ver); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("Iterate1000", func(b *testing.B) {
				for b.Loop() {
					it, err := store.IteratorAtVersion("s", nil, nil, &ver)
					if err != nil {
						b.Fatal(err)
					}
					for n := 0; n < 1000 && it.Valid(); n++ {
						it.Next()
					}
					if err := it.Close(); err != nil {
						b.Fatal(err)
					}
				}
			})
			// includes a synced write, so it is noisier than Get and Iterate1000
			b.Run("PutAtVersion10k", func(b *testing.B) {
				cs := make([]*types.StoreKVPair, 0, len(keys))
				for _, k := range keys {
					cs = append(cs, &types.StoreKVPair{StoreKey: "s", Key: k, Value: []byte("value")})
				}
				v := int64(100)
				for b.Loop() {
					v++
					if err := store.PutAtVersion(v, cs); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
