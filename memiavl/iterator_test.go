package memiavl

import (
	"bytes"
	"fmt"
	"runtime/debug"
	"testing"
	"unsafe"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

func TestIterator(t *testing.T) {
	tree := New(0)
	require.Equal(t, ExpectItems[0], collectIter(tree.Iterator(nil, nil, true)))

	for _, changes := range ChangeSets {
		tree.ApplyChangeSet(changes)
		_, v, err := tree.SaveVersion(true)
		require.NoError(t, err)
		require.Equal(t, ExpectItems[v], collectIter(tree.Iterator(nil, nil, true)))
		require.Equal(t, reverse(ExpectItems[v]), collectIter(tree.Iterator(nil, nil, false)))
	}
}

func TestIteratorRange(t *testing.T) {
	tree := New(0)
	for _, changes := range ChangeSets[:6] {
		tree.ApplyChangeSet(changes)
		_, _, err := tree.SaveVersion(true)
		require.NoError(t, err)
	}

	expItems := []pair{
		{[]byte("aello05"), []byte("world1")},
		{[]byte("aello06"), []byte("world1")},
		{[]byte("aello07"), []byte("world1")},
		{[]byte("aello08"), []byte("world1")},
		{[]byte("aello09"), []byte("world1")},
	}
	require.Equal(t, expItems, collectIter(tree.Iterator([]byte("aello05"), []byte("aello10"), true)))
	require.Equal(t, reverse(expItems), collectIter(tree.Iterator([]byte("aello05"), []byte("aello10"), false)))
}

func TestIteratorZeroCopyDisabledClonesPerPosition(t *testing.T) {
	tmpDir := t.TempDir()
	tree := New(0)
	for _, changes := range ChangeSets[:6] {
		tree.ApplyChangeSet(changes)
		_, _, err := tree.SaveVersion(true)
		require.NoError(t, err)
	}
	require.NoError(t, tree.WriteSnapshot(tmpDir))

	snapshot, err := OpenSnapshot(tmpDir)
	require.NoError(t, err)
	ptree := NewFromSnapshot(snapshot, false, 0)

	iter := ptree.Iterator(nil, nil, true)
	require.True(t, iter.Valid())

	// repeated calls at one position reuse the same clone rather than allocating again
	require.Same(t, unsafe.SliceData(iter.Key()), unsafe.SliceData(iter.Key()))
	require.Same(t, unsafe.SliceData(iter.Value()), unsafe.SliceData(iter.Value()))

	retained := pair{key: iter.Key(), value: iter.Value()}
	want := pair{key: bytes.Clone(retained.key), value: bytes.Clone(retained.value)}

	iter.Next()
	require.True(t, iter.Valid())
	// advancing must hand out a fresh clone, not overwrite what the caller already holds
	require.NotSame(t, unsafe.SliceData(retained.key), unsafe.SliceData(iter.Key()))
	require.NotSame(t, unsafe.SliceData(retained.value), unsafe.SliceData(iter.Value()))

	collected := collectIter(iter)
	require.NoError(t, iter.Close())
	require.NoError(t, ptree.Close())

	// a clone still aliasing the unmapped snapshot faults; make that a failing panic
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	require.Equal(t, want, retained)
	require.Equal(t, ExpectItems[6][1:], collected)
}

type pair struct {
	key, value []byte
}

func collectIter(iter dbm.Iterator) []pair {
	result := []pair{}
	for ; iter.Valid(); iter.Next() {
		result = append(result, pair{key: iter.Key(), value: iter.Value()})
	}
	return result
}

func reverse[S ~[]E, E any](s S) S {
	r := make(S, len(s))
	for i, j := 0, len(s)-1; i <= j; i, j = i+1, j-1 {
		r[i], r[j] = s[j], s[i]
	}
	return r
}

type IteratorRangeSuite struct {
	suite.Suite
	snapshots map[int]*Snapshot
}

// leaf counts give different persisted subtree shapes, including empty and single-leaf roots.
var iterTestLeafCounts = []int{0, 1, 2, 3, 7, 100}

func TestIteratorRangeSuite(t *testing.T) {
	suite.Run(t, new(IteratorRangeSuite))
}

func (s *IteratorRangeSuite) SetupSuite() {
	s.snapshots = make(map[int]*Snapshot)
	for _, leaves := range iterTestLeafCounts {
		tree := New(0)
		for i := 0; i < leaves; i++ {
			tree.set(iterTestKey(2*i), []byte("v"))
		}
		_, _, err := tree.SaveVersion(true)
		s.Require().NoError(err)
		dir := s.T().TempDir()
		s.Require().NoError(tree.WriteSnapshot(dir))
		s.snapshots[leaves], err = OpenSnapshot(dir)
		s.Require().NoError(err)
	}
}

func (s *IteratorRangeSuite) TearDownSuite() {
	for _, snapshot := range s.snapshots {
		s.Require().NoError(snapshot.Close())
	}
}

func iterTestKey(i int) []byte {
	return []byte(fmt.Sprintf("k%04d", i))
}

func (s *IteratorRangeSuite) TestMatchesReference() {
	testCases := []struct {
		name     string
		malleate func(tree *Tree)
	}{
		{"persisted only", func(*Tree) {}},
		{"updates", func(tree *Tree) {
			for i := 0; i < 200; i += 14 {
				tree.set(iterTestKey(i), []byte("updated"))
			}
		}},
		{"inserts and deletes", func(tree *Tree) {
			for i := 1; i < 200; i += 10 {
				tree.set(iterTestKey(i), []byte("inserted"))
			}
			for i := 0; i < 200; i += 6 {
				tree.remove(iterTestKey(i))
			}
		}},
		{"all deleted but one", func(tree *Tree) {
			for i := 2; i < 200; i += 2 {
				tree.remove(iterTestKey(i))
			}
		}},
	}
	bounds := [][]byte{nil, []byte("a"), iterTestKey(0), iterTestKey(1), iterTestKey(50), iterTestKey(51), iterTestKey(198), iterTestKey(199), []byte("z")}

	for _, leaves := range iterTestLeafCounts {
		for _, tc := range testCases {
			s.Run(fmt.Sprintf("%d leaves/%s", leaves, tc.name), func() {
				tree := NewFromSnapshot(s.snapshots[leaves], true, 0)
				tc.malleate(tree)
				var all []pair
				for i := 0; i < 200; i++ {
					if value := tree.Get(iterTestKey(i)); value != nil {
						all = append(all, pair{iterTestKey(i), value})
					}
				}

				for _, start := range bounds {
					for _, end := range bounds {
						expected := []pair{}
						for _, p := range all {
							if (start == nil || bytes.Compare(p.key, start) >= 0) && (end == nil || bytes.Compare(p.key, end) < 0) {
								expected = append(expected, p)
							}
						}
						s.Require().Equal(expected, collectIter(tree.Iterator(start, end, true)), "asc [%s, %s)", start, end)
						s.Require().Equal(reverse(expected), collectIter(tree.Iterator(start, end, false)), "desc [%s, %s)", start, end)
					}
				}
			})
		}
	}
}

func (s *IteratorRangeSuite) TestNextAfterCloseOnClosedSnapshot() {
	tree := New(0)
	for i := 0; i < 7; i++ {
		tree.set(iterTestKey(i), []byte("v"))
	}
	_, _, err := tree.SaveVersion(true)
	s.Require().NoError(err)
	dir := s.T().TempDir()
	s.Require().NoError(tree.WriteSnapshot(dir))
	snapshot, err := OpenSnapshot(dir)
	s.Require().NoError(err)

	iter := NewFromSnapshot(snapshot, true, 0).Iterator(nil, nil, true)
	iter.Next()
	s.Require().True(iter.Valid())
	s.Require().NoError(iter.Close())
	s.Require().NoError(snapshot.Close())

	s.Require().NotPanics(iter.Next)
	s.Require().False(iter.Valid())
}
