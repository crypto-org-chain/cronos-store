package tsrocksdb

/*
#include <stdint.h>
#include <string.h>

// Declared here instead of including rocksdb/c.h, so no rocksdb include path is needed beyond what grocksdb uses.
typedef struct rocksdb_comparator_t rocksdb_comparator_t;
extern rocksdb_comparator_t* rocksdb_comparator_with_ts_create(
    void* state, void (*destructor)(void*),
    int (*compare)(void*, const char*, size_t, const char*, size_t),
    int (*compare_ts)(void*, const char*, size_t, const char*, size_t),
    int (*compare_without_ts)(void*, const char*, size_t, unsigned char, const char*, size_t, unsigned char),
    const char* (*name)(void*), size_t timestamp_size);

#define VDB_TS_SIZE 8
#define VDB_NAME "leveldb.BytewiseComparator.u64ts"

static int vdb_compare_without_ts(void* state, const char* a, size_t alen, unsigned char a_has_ts,
                                  const char* b, size_t blen, unsigned char b_has_ts) {
  if (a_has_ts) alen -= VDB_TS_SIZE;
  if (b_has_ts) blen -= VDB_TS_SIZE;
  size_t n = alen < blen ? alen : blen;
  int r = n ? memcmp(a, b, n) : 0;  // memcmp with a NULL pointer is undefined even for length 0
  if (r != 0) return r;
  return alen < blen ? -1 : (alen > blen ? 1 : 0);
}

static uint64_t vdb_decode_fixed64(const char* p) {
  const unsigned char* u = (const unsigned char*)p;
  uint64_t v = 0;
  for (int i = VDB_TS_SIZE - 1; i >= 0; i--) v = (v << 8) | u[i];
  return v;
}

// A NULL timestamp is rocksdb's "unset" lower bound, which sorts before any set timestamp.
static int vdb_compare_ts(void* state, const char* a, size_t alen, const char* b, size_t blen) {
  if (a == NULL || b == NULL) return (a != NULL) - (b != NULL);
  uint64_t x = vdb_decode_fixed64(a), y = vdb_decode_fixed64(b);
  return x < y ? -1 : (x > y ? 1 : 0);
}

static int vdb_compare(void* state, const char* a, size_t alen, const char* b, size_t blen) {
  int r = vdb_compare_without_ts(state, a, alen, 1, b, blen, 1);
  if (r != 0) return r;
  return -vdb_compare_ts(state, a + alen - VDB_TS_SIZE, VDB_TS_SIZE, b + blen - VDB_TS_SIZE, VDB_TS_SIZE);
}

// Live native comparators, so tests can check which comparator options own, since both order keys the same.
static long vdb_live;

static long vdb_live_count(void) { return __atomic_load_n(&vdb_live, __ATOMIC_RELAXED); }

static void vdb_destroy(void* state) { __atomic_sub_fetch(&vdb_live, 1, __ATOMIC_RELAXED); }

static const char* vdb_name(void* state) { return VDB_NAME; }

static rocksdb_comparator_t* vdb_new_ts_comparator(void) {
  __atomic_add_fetch(&vdb_live, 1, __ATOMIC_RELAXED);
  return rocksdb_comparator_with_ts_create(NULL, vdb_destroy, vdb_compare, vdb_compare_ts,
                                           vdb_compare_without_ts, vdb_name, VDB_TS_SIZE);
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"unsafe"

	"github.com/linxGnu/grocksdb"
)

// Fails to compile unless the C timestamp size equals TimestampSize.
const _ = uint(C.VDB_TS_SIZE-TimestampSize) + uint(TimestampSize-C.VDB_TS_SIZE)

const tsComparatorName = C.VDB_NAME

// CreateTSComparator should behavior identical with rocksdb builtin timestamp comparator.
// we also use the same builtin comparator name so the builtin tools `ldb`/`sst_dump` can work with the database.
// It is also the reference the native comparator is tested against, so the two must change together.
func CreateTSComparator() *grocksdb.Comparator {
	return grocksdb.NewComparatorWithTimestamp(
		tsComparatorName, TimestampSize, compare, compareTS, compareWithoutTS,
	)
}

// newNativeTSComparator orders keys like CreateTSComparator without a Go callback; the caller owns the result.
func newNativeTSComparator() unsafe.Pointer {
	return unsafe.Pointer(C.vdb_new_ts_comparator())
}

// The native* wrappers let tests check the C callbacks against the Go ones; cgo is not allowed in _test.go files.
func nativeCompare(a, b []byte) int {
	return int(C.vdb_compare(nil, cBytes(a), C.size_t(len(a)), cBytes(b), C.size_t(len(b))))
}

func nativeCompareTS(a, b []byte) int {
	return int(C.vdb_compare_ts(nil, cBytes(a), C.size_t(len(a)), cBytes(b), C.size_t(len(b))))
}

func nativeCompareWithoutTS(a []byte, aHasTS bool, b []byte, bHasTS bool) int {
	return int(C.vdb_compare_without_ts(nil, cBytes(a), C.size_t(len(a)), cBool(aHasTS), cBytes(b), C.size_t(len(b)), cBool(bHasTS)))
}

func liveNativeComparators() int64 { return int64(C.vdb_live_count()) }

// cBytes maps a nil slice to NULL, as grocksdb maps NULL to a nil slice for the Go comparator.
func cBytes(b []byte) *C.char { return (*C.char)(unsafe.Pointer(unsafe.SliceData(b))) }

func cBool(v bool) C.uchar {
	if v {
		return 1
	}
	return 0
}

// compareTS compares timestamp as little endian encoded integers.
//
// NOTICE: the behavior must be identical to rocksdb builtin comparator "leveldb.BytewiseComparator.u64ts".
// nil slice means "unset timestamp" (nullptr in C++): unset < any-set, matching the builtin behavior.
// RocksDB calls CompareTimestamp(current_ts, timestamp_lb_) where timestamp_lb_ comes from iter_start_ts;
// when iter_start_ts is not set, timestamp_lb_ is nullptr → bz2 is nil here.
func compareTS(bz1, bz2 []byte) int {
	if bz1 == nil && bz2 == nil {
		return 0
	} else if bz2 == nil {
		return 1 // any set timestamp > unset (nullptr)
	} else if bz1 == nil {
		return -1 // unset (nullptr) < any set timestamp
	}
	ts1 := binary.LittleEndian.Uint64(bz1)
	ts2 := binary.LittleEndian.Uint64(bz2)
	switch {
	case ts1 < ts2:
		return -1
	case ts1 > ts2:
		return 1
	default:
		return 0
	}
}

// compare compares two internal keys with timestamp surfix, larger timestamp comes first.
//
// NOTICE: the behavior must be identical to rocksdb builtin comparator "leveldb.BytewiseComparator.u64ts".
func compare(a, b []byte) int {
	ret := compareWithoutTS(a, true, b, true)
	if ret != 0 {
		return ret
	}
	// Compare timestamp.
	// For the same user key with different timestamps, larger (newer) timestamp
	// comes first, which means seek operation will try to find a version less than or equal to the target version.
	return -compareTS(a[len(a)-TimestampSize:], b[len(b)-TimestampSize:])
}

// compareWithoutTS compares two internal keys without the timestamp part
//
// NOTICE: the behavior must be identical to rocksdb builtin comparator "leveldb.BytewiseComparator.u64ts".
func compareWithoutTS(a []byte, aHasTS bool, b []byte, bHasTS bool) int {
	if aHasTS {
		a = a[:len(a)-TimestampSize]
	}
	if bHasTS {
		b = b[:len(b)-TimestampSize]
	}
	return bytes.Compare(a, b)
}
