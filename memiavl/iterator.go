package memiavl

import (
	"bytes"
	"sort"
)

type Iterator struct {
	// domain of iteration, end is exclusive
	start, end []byte
	ascending  bool
	zeroCopy   bool

	// cache the next key-value pair
	key, value []byte

	// clones of key/value handed out when zeroCopy is off, reset on every Next.
	keyCopy, valueCopy []byte

	valid bool

	stack []Node

	// a persisted subtree's leaves are contiguous and sorted, so they are walked by index instead of by descent
	leafSnapshot      *Snapshot
	leafLow, leafHigh uint32
}

func NewIterator(start, end []byte, ascending bool, root Node, zeroCopy bool) *Iterator {
	iter := &Iterator{
		start:     start,
		end:       end,
		ascending: ascending,
		valid:     true,
		zeroCopy:  zeroCopy,
	}

	if root != nil {
		iter.stack = []Node{root}
	}

	// cache the first key-value
	iter.Next()
	return iter
}

func (iter *Iterator) Domain() ([]byte, []byte) {
	return iter.start, iter.end
}

// Valid implements dbm.Iterator.
func (iter *Iterator) Valid() bool {
	return iter.valid
}

// Error implements dbm.Iterator
func (iter *Iterator) Error() error {
	return nil
}

// Key implements dbm.Iterator
func (iter *Iterator) Key() []byte {
	if !iter.zeroCopy {
		if iter.keyCopy == nil {
			iter.keyCopy = bytes.Clone(iter.key)
		}
		return iter.keyCopy
	}
	return iter.key
}

// Value implements dbm.Iterator
func (iter *Iterator) Value() []byte {
	if !iter.zeroCopy {
		if iter.valueCopy == nil {
			iter.valueCopy = bytes.Clone(iter.value)
		}
		return iter.valueCopy
	}
	return iter.value
}

// Next implements dbm.Iterator
func (iter *Iterator) Next() {
	iter.keyCopy, iter.valueCopy = nil, nil

	for {
		if iter.leafLow < iter.leafHigh {
			iter.nextLeaf()
			return
		}
		if len(iter.stack) == 0 {
			break
		}

		// pop node
		node := iter.stack[len(iter.stack)-1]
		iter.stack = iter.stack[:len(iter.stack)-1]

		if persisted, ok := node.(PersistedNode); ok {
			iter.setLeafRange(persisted)
			continue
		}

		key := node.Key()
		startCmp := bytes.Compare(iter.start, key)
		afterStart := iter.start == nil || startCmp < 0
		beforeEnd := iter.end == nil || bytes.Compare(key, iter.end) < 0

		if node.IsLeaf() {
			startOrAfter := afterStart || startCmp == 0
			if startOrAfter && beforeEnd {
				iter.key = key
				iter.value = node.Value()
				return
			}
		} else {
			// push children to stack
			if iter.ascending {
				if beforeEnd {
					iter.stack = append(iter.stack, node.Right())
				}
				if afterStart {
					iter.stack = append(iter.stack, node.Left())
				}
			} else {
				if afterStart {
					iter.stack = append(iter.stack, node.Left())
				}
				if beforeEnd {
					iter.stack = append(iter.stack, node.Right())
				}
			}
		}
	}

	iter.valid = false
}

// setLeafRange clips the leaves of a persisted subtree to the iterator domain.
func (iter *Iterator) setLeafRange(node PersistedNode) {
	snapshot := node.snapshot
	low, high := node.index, node.index+1
	if !node.isLeaf {
		data := node.branchNode()
		low = getStartLeaf(node.index, data.Size(), uint32(data.PreTrees()))
		high = getEndLeaf(node.index, uint32(data.PreTrees())) + 1
	}

	if iter.start != nil && bytes.Compare(snapshot.LeafKey(low), iter.start) < 0 {
		low += uint32(sort.Search(int(high-low), func(i int) bool {
			return bytes.Compare(snapshot.LeafKey(low+uint32(i)), iter.start) >= 0
		}))
	}
	if iter.end != nil && low < high && bytes.Compare(snapshot.LeafKey(high-1), iter.end) >= 0 {
		high = low + uint32(sort.Search(int(high-low), func(i int) bool {
			return bytes.Compare(snapshot.LeafKey(low+uint32(i)), iter.end) >= 0
		}))
	}

	iter.leafSnapshot, iter.leafLow, iter.leafHigh = snapshot, low, high
}

// nextLeaf emits the next leaf of the active persisted range, which must be non-empty.
func (iter *Iterator) nextLeaf() {
	var index uint32
	if iter.ascending {
		index = iter.leafLow
		iter.leafLow++
	} else {
		iter.leafHigh--
		index = iter.leafHigh
	}
	iter.key, iter.value = iter.leafSnapshot.LeafKeyValue(index)
}

// Close implements dbm.Iterator
func (iter *Iterator) Close() error {
	iter.valid = false
	iter.stack = nil
	iter.leafSnapshot = nil
	iter.leafLow, iter.leafHigh = 0, 0
	return nil
}
