package tsrocksdb

import (
	"encoding/binary"

	"github.com/crypto-org-chain/cronos-store/versiondb"
	"github.com/linxGnu/grocksdb"
)

type rocksDBIterator struct {
	source    *grocksdb.Iterator
	prefixLen int
	// start, end are the caller's unprefixed bounds; rocksdb enforces the prefixed ones set on readOpts.
	start, end []byte
	isReverse  bool

	// see: https://github.com/crypto-org-chain/cronos-store/issues/1683
	skipVersionZero bool

	// readOpts must outlive source, which keeps pointers to its timestamp and iterate bounds.
	readOpts *grocksdb.ReadOptions

	// valid, key and value describe the current entry; key and value are copied out on their first call.
	valid      bool
	key, value []byte

	// err is captured from source.Err() on Close so Error() remains usable after
	// source is nilled out.
	err error
}

var _ versiondb.Iterator = (*rocksDBIterator)(nil)

// iteratorAtVersion bounds its own ReadOptions to the store's [start, end), so rocksdb skips other stores and deleted tails.
func (s Store) iteratorAtVersion(storeKey string, start, end []byte, version *int64, isReverse bool) (versiondb.Iterator, error) {
	if (start != nil && len(start) == 0) || (end != nil && len(end) == 0) {
		return nil, errKeyEmpty
	}

	lower := prependStoreKey(storeKey, start)
	prefixLen := storeKeyPrefixLen(storeKey)
	var upper []byte
	if end == nil {
		upper = cpIncr(lower[:prefixLen])
	} else {
		upper = prependStoreKey(storeKey, end)
	}

	readOpts := newTSReadOptions(version)
	readOpts.SetIterateLowerBound(lower)
	readOpts.SetIterateUpperBound(upper)
	source := s.db.NewIteratorCF(readOpts, s.cfHandle)
	if isReverse {
		source.SeekToLast()
	} else {
		source.SeekToFirst()
	}
	it := &rocksDBIterator{
		source:          source,
		prefixLen:       prefixLen,
		start:           start,
		end:             end,
		isReverse:       isReverse,
		skipVersionZero: s.skipVersionZero,
		readOpts:        readOpts,
	}
	it.settle()
	return it, nil
}

// Domain implements Iterator. Returns the unprefixed bounds to match Key()'s
// stripped-prefix output.
func (itr *rocksDBIterator) Domain() ([]byte, []byte) {
	return itr.start, itr.end
}

// Valid implements Iterator.
func (itr *rocksDBIterator) Valid() bool {
	return itr.valid
}

// Timestamp implements Iterator.
func (itr *rocksDBIterator) Timestamp() []byte {
	itr.assertIsValid()
	return copyBytes(itr.source.TimestampSlice().Data())
}

// Key implements Iterator. The result is shared by calls at the same position and must not be modified.
func (itr *rocksDBIterator) Key() []byte {
	itr.assertIsValid()
	if itr.key == nil {
		itr.key = copyBytes(itr.source.KeySlice().Data()[itr.prefixLen:])
	}
	return itr.key
}

// Value implements Iterator. The result is shared by calls at the same position and must not be modified.
func (itr *rocksDBIterator) Value() []byte {
	itr.assertIsValid()
	if itr.value == nil {
		itr.value = copyBytes(itr.source.ValueSlice().Data())
	}
	return itr.value
}

// Next implements Iterator.
func (itr *rocksDBIterator) Next() {
	itr.assertIsValid()
	itr.step()
	itr.settle()
}

func (itr *rocksDBIterator) step() {
	if itr.isReverse {
		itr.source.Prev()
	} else {
		itr.source.Next()
	}
}

// settle loads the entry under source, skipping version-zero entries when enabled; once source is invalid the iterator stays invalid.
func (itr *rocksDBIterator) settle() {
	itr.key, itr.value = nil, nil
	for itr.source.Valid() {
		if itr.skipVersionZero && binary.LittleEndian.Uint64(itr.source.TimestampSlice().Data()) == 0 {
			itr.step()
			continue
		}
		itr.valid = true
		return
	}
	itr.valid = false
}

// Error implements Iterator.
func (itr *rocksDBIterator) Error() error {
	if itr.source == nil {
		return itr.err
	}
	return itr.source.Err()
}

// Close implements Iterator.
func (itr *rocksDBIterator) Close() error {
	itr.valid = false
	itr.key, itr.value = nil, nil
	if itr.source != nil {
		itr.err = itr.source.Err()
		itr.source.Close()
		itr.source = nil
	}
	if itr.readOpts != nil {
		itr.readOpts.Destroy()
		itr.readOpts = nil
	}
	return itr.err
}

func (itr *rocksDBIterator) assertIsValid() {
	if !itr.valid {
		panic("iterator is invalid")
	}
}

// copyBytes copies borrowed C memory into Go; the result is non-nil even when empty and has no spare capacity, so appends never alias it.
func copyBytes(b []byte) []byte {
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

// moveSliceToBytes frees s and returns a Go copy of its data, or nil if s holds no data.
func moveSliceToBytes(s *grocksdb.Slice) []byte {
	defer s.Free()
	if !s.Exists() {
		return nil
	}
	return copyBytes(s.Data())
}
