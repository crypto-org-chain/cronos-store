package tsrocksdb

import (
	"encoding/binary"

	"github.com/crypto-org-chain/cronos-store/versiondb"
	"github.com/linxGnu/grocksdb"
)

type rocksDBIterator struct {
	source *grocksdb.Iterator
	prefix []byte
	// start, end are the caller's unprefixed bounds; rocksdb enforces the prefixed ones set on readOpts.
	start, end []byte
	isReverse  bool

	// see: https://github.com/crypto-org-chain/cronos-store/issues/1683
	skipVersionZero bool

	// readOpts must outlive the iterator because DBIter holds pointers into the
	// rocksdb_readoptions_t struct (timestamp_ub_ and the iterate bounds).
	// Destroying ReadOptions while the iterator is alive causes a dangling pointer and use-after-free.
	readOpts *grocksdb.ReadOptions

	// valid, key and value describe the current entry; value is copied out on the first Value call.
	valid      bool
	key, value []byte

	// err is captured from source.Err() on Close so Error() remains usable after
	// source is nilled out.
	err error
}

var _ versiondb.Iterator = (*rocksDBIterator)(nil)

// newRocksDBIterator takes ownership of readOpts and bounds it to prefix+[start, end), so rocksdb never visits other stores' keys
// and stops at the bounds instead of stepping over hidden entries past them, such as deleted keys.
func newRocksDBIterator(db *grocksdb.DB, cf *grocksdb.ColumnFamilyHandle, readOpts *grocksdb.ReadOptions, prefix, start, end []byte, isReverse, skipVersionZero bool) *rocksDBIterator {
	lower, upper := iterateWithPrefix(prefix, start, end)
	readOpts.SetIterateLowerBound(lower)
	readOpts.SetIterateUpperBound(upper)
	source := db.NewIteratorCF(readOpts, cf)
	if isReverse {
		source.SeekToLast()
	} else {
		source.SeekToFirst()
	}
	it := &rocksDBIterator{
		source:          source,
		prefix:          prefix,
		start:           start,
		end:             end,
		isReverse:       isReverse,
		skipVersionZero: skipVersionZero,
		readOpts:        readOpts,
	}
	it.settle()
	return it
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
	itr.value = nil
	for itr.source.Valid() {
		if itr.skipVersionZero && binary.LittleEndian.Uint64(itr.source.TimestampSlice().Data()) == 0 {
			itr.step()
			continue
		}
		itr.valid = true
		itr.key = copyBytes(itr.source.KeySlice().Data()[len(itr.prefix):])
		return
	}
	itr.valid = false
	itr.key = nil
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
