package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/iavl"
	iavldb "github.com/cosmos/iavl/db"
	"github.com/crypto-org-chain/cronos-store/memiavl"
	"github.com/crypto-org-chain/cronos-store/versiondb/tsrocksdb"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/suite"

	log "cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/server"
	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

const (
	testOtherStoreKey         = "staking"
	errMsgInvalidVersionRange = "invalid version range"
	errMsgChunkSizeZero       = "invalid --chunk-size: 0, must be at least 1"
	errMsgReadFailed          = "read failed"
	errMsgNoStores            = "no stores"
	errMsgInvalidStoreName    = "invalid store name"
	errMsgZlibLevelTen        = "invalid --zlib-level: 10, must be between 0 and 9"
)

type DumpCmdSuite struct {
	suite.Suite
}

func TestDumpCmdSuite(t *testing.T) {
	suite.Run(t, new(DumpCmdSuite))
}

func (s *DumpCmdSuite) TestDumpChangeSetCmd() {
	db := dbm.NewMemDB()
	tree := iavl.NewMutableTree(iavldb.NewWrapper(dbm.NewPrefixDB(db, []byte(fmt.Sprintf(tsrocksdb.StorePrefixTpl, testStoreKey)))), 0, true, log.NewNopLogger())
	for _, pair := range [][2]string{{"a", "a1"}, {"b", "b2"}, {"a", "a3"}} {
		_, err := tree.Set([]byte(pair[0]), []byte(pair[1]))
		s.Require().NoError(err)
		_, _, err = tree.SaveVersion()
		s.Require().NoError(err)
	}
	var opened, closed bool
	opts := Options{
		DefaultStores: []string{testStoreKey, testOtherStoreKey},
		OpenReadOnlyDB: func(string, dbm.BackendType) (dbm.DB, error) {
			opened = true
			return closeRecordingDB{DB: db, closed: &closed}, nil
		},
	}
	const storeLines = "begin store " + testStoreKey + "\nbegin store " + testOtherStoreKey + "\nskip empty store\n"

	testCases := []struct {
		name      string
		args      []string
		expFiles  map[string]map[int64][]*iavl.KVPair
		expOutput string
		expErrMsg string
	}{
		{
			name: "end defaults to the latest version",
			expFiles: map[string]map[int64][]*iavl.KVPair{
				testStoreKey + "/block-1": {
					1: {{Key: []byte("a"), Value: []byte("a1")}},
					2: {{Key: []byte("b"), Value: []byte("b2")}},
					3: {{Key: []byte("a"), Value: []byte("a3")}},
				},
			},
			expOutput: "end version not specified, default to latest version + 1, 4\n" + storeLines,
		},
		{
			name: "explicit range excludes the end version",
			args: []string{"--" + flagStartVersion, "2", "--" + flagEndVersion, "3"},
			expFiles: map[string]map[int64][]*iavl.KVPair{
				testStoreKey + "/block-2": {2: {{Key: []byte("b"), Value: []byte("b2")}}},
			},
			expOutput: storeLines,
		},
		{
			name: "chunk size splits the range into block files",
			args: []string{"--" + flagChunkSize, "2"},
			expFiles: map[string]map[int64][]*iavl.KVPair{
				testStoreKey + "/block-1": {
					1: {{Key: []byte("a"), Value: []byte("a1")}},
					2: {{Key: []byte("b"), Value: []byte("b2")}},
				},
				testStoreKey + "/block-3": {3: {{Key: []byte("a"), Value: []byte("a3")}}},
			},
			expOutput: "end version not specified, default to latest version + 1, 4\n" + storeLines,
		},
		{
			name:      "empty range at the tip dumps nothing",
			args:      []string{"--" + flagStartVersion, "4"},
			expFiles:  map[string]map[int64][]*iavl.KVPair{},
			expOutput: "end version not specified, default to latest version + 1, 4\n" + storeLines,
		},
		{
			name:      "negative start version",
			args:      []string{"--" + flagStartVersion, "-2"},
			expErrMsg: "invalid start version: -2",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			outDir := filepath.Join(s.T().TempDir(), "out")
			args := append([]string{outDir, "--" + flagConcurrency, "1", "--" + flagZlibLevel, "0"}, tc.args...)
			opened, closed = false, false
			out, err := s.execute(DumpChangeSetCmd(opts), "", args)
			if tc.expErrMsg != "" {
				s.Require().EqualError(err, tc.expErrMsg)
				s.Require().False(opened, "flags must be validated before the db is opened")
				s.Require().NoDirExists(outDir)
				return
			}
			s.Require().NoError(err)
			s.Require().True(closed, "the db must be closed")
			s.Require().Equal(tc.expFiles, s.readDumps(outDir))
			s.Require().Equal(tc.expOutput, out)
		})
	}
}

func (s *DumpCmdSuite) TestDumpMemiavlChangeSetCmd() {
	const chainID = "test_chain"
	home := s.T().TempDir()
	db, err := memiavl.Load(filepath.Join(home, "data", "memiavl.db"), memiavl.Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreKey, testOtherStoreKey},
	}, chainID)
	s.Require().NoError(err)
	for _, changeSets := range [][]*memiavl.NamedChangeSet{
		{{Name: testStoreKey, Changeset: memiavl.ChangeSet{Pairs: []*memiavl.KVPair{{Key: []byte("a"), Value: []byte("a1")}}}}},
		{{Name: testOtherStoreKey, Changeset: memiavl.ChangeSet{Pairs: []*memiavl.KVPair{{Key: []byte("x"), Value: []byte("x2")}}}}},
		{{Name: testStoreKey, Changeset: memiavl.ChangeSet{Pairs: []*memiavl.KVPair{{Key: []byte("a"), Value: []byte("a3")}}}}},
	} {
		s.Require().NoError(db.ApplyChangeSets(changeSets))
		_, err := db.Commit()
		s.Require().NoError(err)
	}
	s.Require().NoError(db.Close())

	emptyHome := s.T().TempDir()
	emptyDB, err := memiavl.Load(filepath.Join(emptyHome, "data", "memiavl.db"), memiavl.Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreKey},
	}, chainID)
	s.Require().NoError(err)
	s.Require().NoError(emptyDB.Close())

	testCases := []struct {
		name      string
		home      string
		args      []string
		expFiles  map[string]map[int64][]*iavl.KVPair
		expOutput string
		expErrMsg string
	}{
		{
			name: "start defaults to the first version of each store",
			expFiles: map[string]map[int64][]*iavl.KVPair{
				testStoreKey + "/block-1": {
					1: {{Key: []byte("a"), Value: []byte("a1")}},
					2: nil,
					3: {{Key: []byte("a"), Value: []byte("a3")}},
				},
				testOtherStoreKey + "/block-2": {
					2: {{Key: []byte("x"), Value: []byte("x2")}},
					3: nil,
				},
			},
			expOutput: "end version not specified, default to latest version + 1, 4\n" +
				"begin store " + testStoreKey + " from 1 to 4\n" +
				"begin store " + testOtherStoreKey + " from 2 to 4\n",
		},
		{
			name: "explicit range starts at the given version",
			args: []string{"--" + flagStartVersion, "2", "--" + flagEndVersion, "3"},
			expFiles: map[string]map[int64][]*iavl.KVPair{
				testStoreKey + "/block-2":      {2: nil},
				testOtherStoreKey + "/block-2": {2: {{Key: []byte("x"), Value: []byte("x2")}}},
			},
			expOutput: "begin store " + testStoreKey + " from 2 to 3\n" +
				"begin store " + testOtherStoreKey + " from 2 to 3\n",
		},
		{
			name: "chunk size splits each store's range into block files",
			args: []string{"--" + flagChunkSize, "2"},
			expFiles: map[string]map[int64][]*iavl.KVPair{
				testStoreKey + "/block-1": {
					1: {{Key: []byte("a"), Value: []byte("a1")}},
					2: nil,
				},
				testStoreKey + "/block-3": {3: {{Key: []byte("a"), Value: []byte("a3")}}},
				testOtherStoreKey + "/block-2": {
					2: {{Key: []byte("x"), Value: []byte("x2")}},
					3: nil,
				},
			},
			expOutput: "end version not specified, default to latest version + 1, 4\n" +
				"begin store " + testStoreKey + " from 1 to 4\n" +
				"begin store " + testOtherStoreKey + " from 2 to 4\n",
		},
		{
			name: "stores missing from the range or the db are skipped",
			args: []string{"--" + flagEndVersion, "2", "--" + flagStores, testStoreKey + " " + testOtherStoreKey + " unknown"},
			expFiles: map[string]map[int64][]*iavl.KVPair{
				testStoreKey + "/block-1": {1: {{Key: []byte("a"), Value: []byte("a1")}}},
			},
			expOutput: "begin store " + testStoreKey + " from 1 to 2\n" +
				"skip store " + testOtherStoreKey + " due to empty range\n" +
				"skip unknown store unknown\n",
		},
		{
			name:      "empty wal creates no output dir",
			home:      emptyHome,
			expOutput: "memiavl wal is empty, nothing to dump\n",
		},
		{
			name:      "range ending at the first wal version is empty",
			args:      []string{"--" + flagEndVersion, "1"},
			expErrMsg: "invalid version range: 1 >= 1",
		},
		{
			name:      "start beyond the latest version",
			args:      []string{"--" + flagStartVersion, "4"},
			expErrMsg: "invalid version range: 4 >= 4",
		},
		{
			name:      "negative end version",
			args:      []string{"--" + flagEndVersion, "-3"},
			expErrMsg: "invalid end version: -3",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			outDir := filepath.Join(s.T().TempDir(), "out")
			args := append([]string{outDir, "--" + flagChainId, chainID, "--" + flagZlibLevel, "0"}, tc.args...)
			caseHome := home
			if tc.home != "" {
				caseHome = tc.home
			}
			out, err := s.execute(DumpMemiavlChangeSetCmd(Options{DefaultStores: []string{testStoreKey, testOtherStoreKey}}), caseHome, args)
			if tc.expErrMsg != "" {
				s.Require().EqualError(err, tc.expErrMsg)
				s.Require().NoDirExists(outDir)
				return
			}
			s.Require().NoError(err)
			s.Require().Equal(tc.expFiles, s.readDumps(outDir))
			s.Require().Equal(tc.expOutput, out)
		})
	}
}

func (s *DumpCmdSuite) TestDumpVersionDBChangeSetCmd() {
	changeSets := map[int64][]*types.StoreKVPair{
		1: {{StoreKey: testStoreKey, Key: []byte("a"), Value: []byte("a1")}},
		2: {
			{StoreKey: testStoreKey, Key: []byte("b"), Value: []byte("b2")},
			{StoreKey: testOtherStoreKey, Key: []byte("x"), Value: []byte("x2")},
		},
		3: {
			{StoreKey: testStoreKey, Key: []byte("a"), Value: []byte("a3")},
			{StoreKey: testStoreKey, Key: []byte("b"), Delete: true},
		},
	}
	populate := func(dir string) {
		store, err := tsrocksdb.NewStore(dir)
		s.Require().NoError(err)
		for version := int64(1); version <= 3; version++ {
			s.Require().NoError(store.PutAtVersion(version, changeSets[version]))
		}
		s.Require().NoError(store.Flush())
		s.Require().NoError(store.Close())
		ssts, err := filepath.Glob(filepath.Join(dir, "*.sst"))
		s.Require().NoError(err)
		s.Require().NotEmpty(ssts, "the dump must read flushed SST files")
	}
	expDumps := map[string]map[int64][]*iavl.KVPair{
		testStoreKey: {
			1: {{Key: []byte("a"), Value: []byte("a1")}},
			2: {{Key: []byte("b"), Value: []byte("b2")}},
			3: {{Key: []byte("a"), Value: []byte("a3")}},
		},
		testOtherStoreKey: {
			1: nil,
			2: {{Key: []byte("x"), Value: []byte("x2")}},
			3: nil,
		},
	}

	testCases := []struct {
		name        string
		malleate    func(dir string)
		args        []string
		stores      []string
		expVersions []int64
		expOutput   string
		expErrMsg   string
	}{
		{
			name:        "end defaults to the latest version",
			malleate:    populate,
			args:        []string{"--" + flagStartVersion, "1"},
			expVersions: []int64{1, 2, 3},
			expOutput:   "end version not specified, default to latest version + 1, 4\n",
		},
		{
			name:      "start version is required",
			malleate:  populate,
			expErrMsg: `required flag(s) "` + flagStartVersion + `" not set`,
		},
		{
			name:        "explicit range is end-exclusive",
			malleate:    populate,
			args:        []string{"--" + flagStartVersion, "2", "--" + flagEndVersion, "3"},
			expVersions: []int64{2},
		},
		{
			name:      "empty range",
			malleate:  populate,
			args:      []string{"--" + flagStartVersion, "3", "--" + flagEndVersion, "3"},
			expErrMsg: errMsgInvalidVersionRange,
		},
		{
			name:      "negative start version is rejected before opening the db",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "-1"},
			expErrMsg: "invalid start version: -1",
		},
		{
			name:      "negative end version is rejected before opening the db",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "1", "--" + flagEndVersion, "-1"},
			expErrMsg: "invalid end version: -1",
		},
		{
			name:      "missing db is not created",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "1"},
			expErrMsg: "IO error",
		},
		{
			name:      "start beyond the latest version",
			malleate:  populate,
			args:      []string{"--" + flagStartVersion, "5"},
			expErrMsg: errMsgInvalidVersionRange,
		},
		{
			name:        "passes split the range without changing the output",
			malleate:    populate,
			args:        []string{"--" + flagStartVersion, "1", "--" + flagEndVersion, "4", "--" + flagVersionsPerPass, "2"},
			expVersions: []int64{1, 2, 3},
		},
		{
			name:      "versions-per-pass 0 is rejected before opening the db",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "1", "--" + flagVersionsPerPass, "0"},
			expErrMsg: "invalid --versions-per-pass: 0, must be at least 1",
		},
		{
			name:      "empty store list is rejected before opening the db",
			malleate:  func(string) {},
			args:      []string{"--" + flagStartVersion, "1"},
			stores:    []string{},
			expErrMsg: errMsgNoStores,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			dir := filepath.Join(s.T().TempDir(), "versiondb")
			outDir := filepath.Join(s.T().TempDir(), "out")

			tc.malleate(dir)
			_, statErr := os.Stat(dir)
			dbExisted := statErr == nil

			stores := []string{testStoreKey, testOtherStoreKey}
			if tc.stores != nil {
				stores = tc.stores
			}
			out, err := s.execute(DumpVersionDBChangeSetCmd(stores), "", append([]string{dir, outDir}, tc.args...))
			if tc.expErrMsg != "" {
				s.Require().ErrorContains(err, tc.expErrMsg)
				s.Require().NoDirExists(outDir)
				_, statErr := os.Stat(dir)
				s.Require().Equal(dbExisted, statErr == nil, "source db must not be created")
				return
			}
			s.Require().NoError(err)

			var expOut strings.Builder
			expOut.WriteString(tc.expOutput)
			expFiles := make(map[string]map[int64][]*iavl.KVPair)
			for _, storeKey := range []string{testStoreKey, testOtherStoreKey} {
				for _, version := range tc.expVersions {
					expFiles[fmt.Sprintf("%s-%d", storeKey, version)] = map[int64][]*iavl.KVPair{version: expDumps[storeKey][version]}
					fmt.Fprintf(&expOut, "begin dumping versiondb changeset %s at version %d\n", storeKey, version)
					fmt.Fprintf(&expOut, "finish dumping versiondb changeset %s at version %d\n", storeKey, version)
				}
			}
			s.Require().Equal(expFiles, s.readDumps(outDir))
			s.Require().Equal(expOut.String(), out)
		})
	}
}

func (s *DumpCmdSuite) TestDumpCmdsRejectInvalidFlags() {
	var (
		opened, closed bool
		db             dbm.DB
	)
	openReadOnlyDB := func(string, dbm.BackendType) (dbm.DB, error) {
		opened = true
		if db == nil {
			return nil, errors.New("open failed")
		}
		return closeRecordingDB{DB: db, closed: &closed}, nil
	}

	testCases := []struct {
		name          string
		newCmd        func(Options) *cobra.Command
		args          []string
		defaultStores []string
		db            dbm.DB
		expErrMsg     string
		expOpened     bool
	}{
		{
			name:          "dump rejects an empty store list",
			newCmd:        DumpChangeSetCmd,
			defaultStores: []string{},
			expErrMsg:     errMsgNoStores,
		},
		{
			name:      "dump rejects a zlib level above 9",
			newCmd:    DumpChangeSetCmd,
			args:      []string{"--" + flagZlibLevel, "10"},
			expErrMsg: errMsgZlibLevelTen,
		},
		{
			name:      "dump rejects a negative zlib level",
			newCmd:    DumpChangeSetCmd,
			args:      []string{"--" + flagZlibLevel, "-1"},
			expErrMsg: "invalid --zlib-level: -1, must be between 0 and 9",
		},
		{
			name:      "dump rejects zero chunk size",
			newCmd:    DumpChangeSetCmd,
			args:      []string{"--" + flagChunkSize, "0"},
			expErrMsg: errMsgChunkSizeZero,
		},
		{
			name:      "dump rejects zero concurrency",
			newCmd:    DumpChangeSetCmd,
			args:      []string{"--" + flagConcurrency, "0"},
			expErrMsg: "invalid --concurrency: 0, must be at least 1",
		},
		{
			name:      "dump rejects negative concurrency",
			newCmd:    DumpChangeSetCmd,
			args:      []string{"--" + flagConcurrency, "-1"},
			expErrMsg: "invalid --concurrency: -1, must be at least 1",
		},
		{
			name:      "dump opens the db once flags are valid",
			newCmd:    DumpChangeSetCmd,
			expErrMsg: "open failed",
			expOpened: true,
		},
		{
			name:      "dump creates no output dir when resolving the range fails",
			newCmd:    DumpChangeSetCmd,
			db:        unreadableDB{dbm.NewMemDB()},
			expErrMsg: errMsgReadFailed,
			expOpened: true,
		},
		{
			name:      "dump-memiavl rejects zero chunk size",
			newCmd:    DumpMemiavlChangeSetCmd,
			args:      []string{"--" + flagChunkSize, "0"},
			expErrMsg: errMsgChunkSizeZero,
		},
		{
			name:          "dump-memiavl rejects an empty store list",
			newCmd:        DumpMemiavlChangeSetCmd,
			defaultStores: []string{},
			expErrMsg:     errMsgNoStores,
		},
		{
			name:      "dump-memiavl rejects a zlib level above 9",
			newCmd:    DumpMemiavlChangeSetCmd,
			args:      []string{"--" + flagZlibLevel, "10"},
			expErrMsg: errMsgZlibLevelTen,
		},
		{
			name:      "dump-memiavl creates no output dir when the db fails to load",
			newCmd:    DumpMemiavlChangeSetCmd,
			expErrMsg: "memiavl.db",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			opened, closed, db = false, false, tc.db
			opts := Options{DefaultStores: []string{testStoreKey}, OpenReadOnlyDB: openReadOnlyDB}
			if tc.defaultStores != nil {
				opts.DefaultStores = tc.defaultStores
			}
			outDir := filepath.Join(s.T().TempDir(), "out")
			_, err := s.execute(tc.newCmd(opts), s.T().TempDir(), append([]string{outDir}, tc.args...))
			s.Require().ErrorContains(err, tc.expErrMsg)
			s.Require().Equal(tc.expOpened, opened)
			s.Require().Equal(tc.db != nil, closed, "an opened db must be closed")
			s.Require().NoDirExists(outDir)
		})
	}
}

type closeRecordingDB struct {
	dbm.DB
	closed *bool
}

func (db closeRecordingDB) Close() error {
	*db.closed = true
	return db.DB.Close()
}

type unreadableDB struct{ dbm.DB }

func (unreadableDB) Get([]byte) ([]byte, error) { return nil, errors.New(errMsgReadFailed) }

func (unreadableDB) Has([]byte) (bool, error) { return false, errors.New(errMsgReadFailed) }

func (unreadableDB) Iterator(_, _ []byte) (dbm.Iterator, error) {
	return nil, errors.New(errMsgReadFailed)
}

func (unreadableDB) ReverseIterator(_, _ []byte) (dbm.Iterator, error) {
	return nil, errors.New(errMsgReadFailed)
}

func (s *DumpCmdSuite) execute(cmd *cobra.Command, home string, args []string) (string, error) {
	serverCtx := server.NewDefaultContext()
	serverCtx.Viper.Set(flags.FlagHome, home)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.WithValue(context.Background(), server.ServerContextKey, serverCtx))
	return out.String(), err
}

// readDumps returns nil if dir does not exist.
func (s *DumpCmdSuite) readDumps(dir string) map[string]map[int64][]*iavl.KVPair {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	dumps := make(map[string]map[int64][]*iavl.KVPair)
	s.Require().NoError(filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		dump := make(map[int64][]*iavl.KVPair)
		dumps[name] = dump
		return withChangeSetFile(path, func(reader Reader) error {
			_, err := IterateChangeSets(reader, func(version int64, changeSet *iavl.ChangeSet) (bool, error) {
				dump[version] = changeSet.Pairs
				return true, nil
			})
			return err
		})
	}))
	return dumps
}

func (s *DumpCmdSuite) TestSplitWorkLoad() {
	testCases := []struct {
		name    string
		workers int
		full    Range
		exp     []Range
	}{
		{name: "even split", workers: 2, full: Range{Start: 1, End: 5}, exp: []Range{{1, 3}, {3, 5}}},
		{name: "size rounds up", workers: 2, full: Range{Start: 1, End: 6}, exp: []Range{{1, 4}, {4, 6}}},
		{name: "more workers than versions", workers: 8, full: Range{Start: 1, End: 3}, exp: []Range{{1, 2}, {2, 3}}},
		{name: "empty range has no work", workers: 2, full: Range{Start: 3, End: 3}},
		{name: "inverted range", workers: 1, full: Range{Start: 5, End: 3}},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.Require().Equal(tc.exp, splitWorkLoad(tc.workers, tc.full))
		})
	}
}

func (s *DumpCmdSuite) TestWriteChangeSetFileMissingDir() {
	err := writeChangeSetFile(filepath.Join(s.T().TempDir(), "missing", "changeset"), 1, &iavl.ChangeSet{})
	s.Require().ErrorIs(err, os.ErrNotExist)
}
