package memiavl

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkIteratorRepeatedKeyAccess(b *testing.B) {
	tmpDir := b.TempDir()
	tree := New(0)
	for _, changes := range ChangeSets[:6] {
		tree.ApplyChangeSet(changes)
		if _, _, err := tree.SaveVersion(true); err != nil {
			b.Fatal(err)
		}
	}
	if err := tree.WriteSnapshot(tmpDir); err != nil {
		b.Fatal(err)
	}

	snapshot, err := OpenSnapshot(tmpDir)
	if err != nil {
		b.Fatal(err)
	}
	ptree := NewFromSnapshot(snapshot, false, 0)
	b.Cleanup(func() { ptree.Close() })

	b.ResetTimer()
	b.ReportAllocs()
	var sink int
	for i := 0; i < b.N; i++ {
		iter := ptree.Iterator(nil, nil, true)
		for ; iter.Valid(); iter.Next() {
			sink += len(iter.Key()) + len(iter.Key()) + len(iter.Key()) + len(iter.Value())
		}
		if err := iter.Close(); err != nil {
			b.Fatal(err)
		}
	}
	_ = sink
}

func BenchmarkIterator(b *testing.B) {
	const keyCount = 100_000
	tree := New(0)
	for i := 0; i < keyCount; i++ {
		tree.set(int64ToItemT(uint64(i)).key, []byte("value"))
	}
	_, _, err := tree.SaveVersion(true)
	require.NoError(b, err)

	snapshotDir := b.TempDir()
	require.NoError(b, tree.WriteSnapshot(snapshotDir))
	snapshot, err := OpenSnapshot(snapshotDir)
	require.NoError(b, err)
	defer snapshot.Close()

	diskTree := NewFromSnapshot(snapshot, true, 0)
	mixedTree := NewFromSnapshot(snapshot, true, 0)
	for i := 0; i < keyCount; i += 100 {
		mixedTree.set(int64ToItemT(uint64(i)).key, []byte("updated"))
	}

	rangeStart := int64ToItemT(keyCount / 2).key
	rangeEnd := int64ToItemT(keyCount/2 + 100).key
	cases := []struct {
		name       string
		tree       *Tree
		start, end []byte
		ascending  bool
		expected   int
	}{
		{"disk/full/asc", diskTree, nil, nil, true, keyCount},
		{"disk/full/desc", diskTree, nil, nil, false, keyCount},
		{"disk/range100/asc", diskTree, rangeStart, rangeEnd, true, 100},
		{"disk/range100/desc", diskTree, rangeStart, rangeEnd, false, 100},
		{"mixed/full/asc", mixedTree, nil, nil, true, keyCount},
		{"mixed/range100/asc", mixedTree, rangeStart, rangeEnd, true, 100},
		{"mem/full/asc", tree, nil, nil, true, keyCount},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				count := 0
				for iter := tc.tree.Iterator(tc.start, tc.end, tc.ascending); iter.Valid(); iter.Next() {
					count++
				}
				if count != tc.expected {
					b.Fatalf("expected %d items, got %d", tc.expected, count)
				}
			}
		})
	}
}
