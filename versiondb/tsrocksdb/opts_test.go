package tsrocksdb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/crypto-org-chain/cronos-store/versiondb"
	"github.com/linxGnu/grocksdb"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

type OptsSuite struct {
	suite.Suite
}

func TestOptsSuite(t *testing.T) {
	suite.Run(t, new(OptsSuite))
}

func (s *OptsSuite) TestFlushedFilesAreCompressed() {
	store, err := NewStore(s.T().TempDir())
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(store.Close()) })

	var raw int
	ch := make(chan versiondb.ImportEntry, 20_000)
	for i := 0; i < cap(ch); i++ {
		key := fmt.Appendf(nil, "k%08d", i)
		value := fmt.Appendf(nil, `{"address":"0x%040x","balance":"%d"}`, i, i*1000)
		raw += len(prependStoreKey(testStoreKey, key)) + TimestampSize + len(value)
		ch <- versiondb.ImportEntry{StoreKey: testStoreKey, Key: key, Value: value}
	}
	close(ch)
	s.Require().NoError(store.Import(1, ch))
	s.Require().NoError(store.Flush())

	size, ok := store.db.GetIntPropertyCF("rocksdb.live-sst-files-size", store.cfHandle)
	s.Require().True(ok)
	s.Require().NotZero(size)
	s.Require().Less(float64(size)/float64(raw), 0.5, "flushed sst files are not compressed")
}

// NewVersionDBOpts frees its cache and table option handles, so dbs and sst writers must rely on rocksdb's own references.
func (s *OptsSuite) TestBlockTableOptionsOutliveHandles() {
	key, value := []byte("k"), []byte("v")
	testCases := []struct {
		name  string
		write func(dir string, key, value []byte)
		open  func(dir string) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error)
	}{
		{"OpenVersionDB reads a flushed file", s.flush, OpenVersionDB},
		{"OpenVersionDBForReadOnly reads a flushed file", s.flush, func(dir string) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
			return OpenVersionDBForReadOnly(dir, false)
		}},
		{"OpenVersionDBAndTrimHistory reads a flushed file", s.flush, func(dir string) (*grocksdb.DB, *grocksdb.ColumnFamilyHandle, error) {
			return OpenVersionDBAndTrimHistory(dir, 1)
		}},
		{"OpenVersionDB reads an ingested sst writer file", s.ingest, OpenVersionDB},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			dir := s.T().TempDir()
			tc.write(dir, key, value)

			db, cfHandle, err := tc.open(dir)
			s.Require().NoError(err)
			defer db.Close()
			defer cfHandle.Destroy()
			readOpts := newTSReadOptions(nil)
			defer readOpts.Destroy()

			got, err := db.GetCF(readOpts, cfHandle, prependStoreKey(testStoreKey, key))
			s.Require().NoError(err)
			defer got.Free()
			s.Require().Equal(value, got.Data())

			capacity, ok := db.GetIntPropertyCF("rocksdb.block-cache-capacity", cfHandle)
			s.Require().True(ok)
			s.Require().Equal(uint64(1<<30), capacity)
			usage, ok := db.GetIntPropertyCF("rocksdb.block-cache-usage", cfHandle)
			s.Require().True(ok)
			s.Require().NotZero(usage)

			props := db.GetPropertyCF("rocksdb.aggregated-table-properties", cfHandle)
			s.Require().Contains(props, "filter block size=")
			s.Require().NotContains(props, "filter block size=0;", "sst file has no filter block")
		})
	}
}

// the open db keeps raw pointers into the options it was opened with, such as the timestamp comparator
func (s *OptsSuite) TestStoreKeepsOpenOptionsUntilClose() {
	testCases := []struct {
		name   string
		reopen func(dir string) (Store, error)
	}{
		{"NewStore", NewStore},
		{"NewReadOnlyStore", func(dir string) (Store, error) { return NewReadOnlyStore(dir, false) }},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			dir := s.T().TempDir()
			store, err := NewStore(dir)
			s.Require().NoError(err)
			key := []byte("k")
			for version := int64(1); version <= 3; version++ {
				s.Require().NoError(store.PutAtVersion(version, []*types.StoreKVPair{
					{StoreKey: testStoreKey, Key: key, Value: []byte{byte(version)}},
				}))
				s.Require().NoError(store.Flush())
			}
			compactOpts := grocksdb.NewCompactRangeOptions()
			defer compactOpts.Destroy()
			store.db.CompactRangeCFOpt(store.cfHandle, grocksdb.Range{}, compactOpts)
			s.Require().NoError(store.Close())

			store, err = tc.reopen(dir)
			s.Require().NoError(err)
			defer store.Close()
			version := int64(2)
			value, err := store.GetAtVersion(testStoreKey, key, &version)
			s.Require().NoError(err)
			s.Require().Equal([]byte{2}, value)
			it, err := store.ReverseIteratorAtVersion(testStoreKey, nil, nil, nil)
			s.Require().NoError(err)
			defer it.Close()
			s.Require().True(it.Valid())
			s.Require().Equal([]byte{3}, it.Value())
		})
	}
}

func (s *OptsSuite) TestOpenStoreFreesOptions() {
	testCases := []struct {
		name    string
		open    openFunc
		wantErr bool
	}{
		{"freed on Close", grocksdb.OpenDbColumnFamilies, false},
		{"freed when open fails", func(*grocksdb.Options, string, []string, []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
			return nil, nil, errors.New("open failed")
		}, true},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			before := liveNativeComparators()
			var passed []any
			store, err := openStore(s.T().TempDir(), newDefaultDBOpts(), func(opts *grocksdb.Options, dir string, cfNames []string, cfOpts []*grocksdb.Options) (*grocksdb.DB, []*grocksdb.ColumnFamilyHandle, error) {
				passed = []any{opts}
				for _, o := range cfOpts {
					passed = append(passed, o)
				}
				return tc.open(opts, dir, cfNames, cfOpts)
			})
			if tc.wantErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(err)
				s.Require().Equal(before+1, liveNativeComparators(), "options freed while the db is open")
				s.Require().NoError(store.Close())
			}
			s.Require().Equal(before, liveNativeComparators(), "options not freed after Close")
			s.requireFreed(passed...)
		})
	}
}

func (s *OptsSuite) TestSSTFileWriterFreesOptionsOnDestroy() {
	before := liveNativeComparators()
	w := NewSSTFileWriter(NewVersionDBOpts(true))
	s.Require().Equal(before+1, liveNativeComparators(), "options freed while the writer is open")
	w.Destroy()
	s.Require().Equal(before, liveNativeComparators(), "options not freed after Destroy")
	s.requireFreed(w.SSTFileWriter, w.opts, w.envOpts)
}

// requireFreed reads grocksdb's unexported C handle, which Destroy sets to nil.
func (s *OptsSuite) requireFreed(handles ...any) {
	s.Require().NotEmpty(handles)
	for _, h := range handles {
		c := reflect.ValueOf(h).Elem().FieldByName("c")
		s.Require().True(c.IsValid(), "%T has no c field, update requireFreed", h)
		s.Require().True(c.IsNil(), "%T not freed", h)
	}
}

func (s *OptsSuite) flush(dir string, key, value []byte) {
	store, err := NewStore(dir)
	s.Require().NoError(err)
	s.Require().NoError(store.PutAtVersion(1, []*types.StoreKVPair{{StoreKey: testStoreKey, Key: key, Value: value}}))
	s.Require().NoError(store.Flush())
	s.Require().NoError(store.Close())
}

func (s *OptsSuite) ingest(dir string, key, value []byte) {
	var ts [TimestampSize]byte
	binary.LittleEndian.PutUint64(ts[:], 1)
	sstPath := filepath.Join(s.T().TempDir(), "versiondb.sst")
	w := newTestSSTWriter(s.T())
	s.Require().NoError(w.Open(sstPath))
	s.Require().NoError(w.PutWithTS(prependStoreKey(testStoreKey, key), ts[:], value))
	s.Require().NoError(w.Finish())

	store, err := NewStore(dir)
	s.Require().NoError(err)
	s.Require().NoError(store.IngestExternalFile([]string{sstPath}, false))
	s.Require().NoError(store.Close())
}

func newTestSSTWriter(t *testing.T) *SSTFileWriter {
	t.Helper()
	w := NewSSTFileWriter(NewVersionDBOpts(true))
	t.Cleanup(w.Destroy)
	return w
}
