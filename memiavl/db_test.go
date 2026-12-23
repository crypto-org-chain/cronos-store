package memiavl

import (
	"bytes"
	"encoding/hex"
	"errors"
	fmt "fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/tidwall/wal"
	"github.com/zbiljic/go-filelock"
)

const TestAppChainID = "test_chain"

func TestRewriteSnapshot(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)

	for i, changes := range ChangeSets {
		cs := []*NamedChangeSet{
			{
				Name:      testStoreName,
				Changeset: changes,
			},
		}
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			require.NoError(t, db.ApplyChangeSets(cs))
			v, err := db.Commit()
			require.NoError(t, err)
			require.Equal(t, i+1, int(v))
			require.Equal(t, RefHashes[i], db.lastCommitInfo.StoreInfos[0].CommitId.Hash)
			require.NoError(t, db.RewriteSnapshot())
			require.NoError(t, db.Reload())
		})
	}
}

func TestFsyncDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, fsyncDir(dir))

	oldPath := filepath.Join(dir, "old-name")
	newPath := filepath.Join(dir, "new-name")
	require.NoError(t, os.WriteFile(oldPath, []byte("data"), 0o600))
	require.NoError(t, os.Rename(oldPath, newPath))
	require.NoError(t, fsyncDir(dir))

	_, err := os.Stat(newPath)
	require.NoError(t, err)

	require.Error(t, fsyncDir(filepath.Join(dir, "does-not-exist")))
}

func TestUpdateCurrentSymlink(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "snapshot-a"), os.ModePerm))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "snapshot-b"), os.ModePerm))

	require.NoError(t, updateCurrentSymlink(dir, "snapshot-a"))
	target, err := os.Readlink(currentPath(dir))
	require.NoError(t, err)
	require.Equal(t, "snapshot-a", target)

	require.NoError(t, updateCurrentSymlink(dir, "snapshot-b"))
	target, err = os.Readlink(currentPath(dir))
	require.NoError(t, err)
	require.Equal(t, "snapshot-b", target)
}

func TestRemoveSnapshotDir(t *testing.T) {
	dbDir := t.TempDir()
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			require.NoError(t, err)
		}
	}(dbDir)

	snapshotDir := filepath.Join(dbDir, snapshotName(0))
	tmpDir := snapshotDir + TmpSuffix
	if err := os.MkdirAll(tmpDir, os.ModePerm); err != nil {
		t.Fatalf("Failed to create dummy snapshot directory: %v", err)
	}
	db, err := Load(dbDir, Options{
		CreateIfMissing:    true,
		InitialStores:      []string{testStoreName},
		SnapshotKeepRecent: 0,
	}, TestAppChainID)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = os.Stat(tmpDir)
	require.True(t, os.IsNotExist(err), "Expected temporary snapshot directory to be deleted, but it still exists")

	err = os.MkdirAll(tmpDir, os.ModePerm)
	require.NoError(t, err)

	_, err = Load(dbDir, Options{
		ReadOnly: true,
	}, TestAppChainID)
	require.NoError(t, err)

	_, err = os.Stat(tmpDir)
	require.False(t, os.IsNotExist(err))

	db, err = Load(dbDir, Options{}, TestAppChainID)
	require.NoError(t, err)

	_, err = os.Stat(tmpDir)
	require.True(t, os.IsNotExist(err))

	require.NoError(t, db.Close())
}

func TestRewriteSnapshotBackground(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing:    true,
		InitialStores:      []string{testStoreName},
		SnapshotKeepRecent: 0, // only a single snapshot is kept
	}, TestAppChainID)
	require.NoError(t, err)

	for i, changes := range ChangeSets {
		cs := []*NamedChangeSet{
			{
				Name:      testStoreName,
				Changeset: changes,
			},
		}
		require.NoError(t, db.ApplyChangeSets(cs))
		v, err := db.Commit()
		require.NoError(t, err)
		require.Equal(t, i+1, int(v))
		require.Equal(t, RefHashes[i], db.lastCommitInfo.StoreInfos[0].CommitId.Hash)

		_ = db.RewriteSnapshotBackground()
		time.Sleep(time.Millisecond * 20)
	}

	for db.snapshotRewriteChan != nil {
		require.NoError(t, db.checkAsyncTasks())
	}

	db.pruneSnapshotLock.Lock()
	defer db.pruneSnapshotLock.Unlock()

	entries, err := os.ReadDir(db.dir)
	require.NoError(t, err)

	// three files: snapshot, current link, wal, LOCK
	require.Equal(t, 4, len(entries))
}

func TestRewriteSnapshotBackgroundPreservesCacheSize(t *testing.T) {
	const cacheSize = 100

	db, err := Load(t.TempDir(), Options{
		CreateIfMissing:    true,
		InitialStores:      []string{testStoreName},
		SnapshotKeepRecent: 0,
		CacheSize:          cacheSize,
	}, TestAppChainID)
	require.NoError(t, err)
	// Close waits for the snapshot prune goroutine, which otherwise races with TempDir cleanup
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	cs := []*NamedChangeSet{
		{
			Name:      testStoreName,
			Changeset: ChangeSets[0],
		},
	}
	require.NoError(t, db.ApplyChangeSets(cs))
	_, err = db.Commit()
	require.NoError(t, err)

	require.NoError(t, db.RewriteSnapshotBackground())
	for db.snapshotRewriteChan != nil {
		require.NoError(t, db.checkAsyncTasks())
	}

	// checkAsyncTasks above already joined the background rewrite goroutine,
	// so no concurrent writer remains and db.mtx isn't needed here.
	require.Equal(t, cacheSize, db.cacheSize)
	for _, entry := range db.trees {
		require.NotNil(t, entry.cache, "tree %q lost its cache after background snapshot rewrite", entry.Name)
	}
}

func TestReloadRetainsSnapshotForCopy(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)

	// commit a known key and make it snapshot-backed
	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshot())
	require.NoError(t, db.Reload())

	// a copy shares the live mmap'd snapshot
	cp := db.Copy()
	require.Equal(t, []byte("v"), cp.TreeByName(testStoreName).Get([]byte("k")))

	// one more reload cycle: the old code munmaps the copy's snapshot here.
	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k2", "v2")))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshot())
	require.NoError(t, db.Reload())

	// the copy must still read correctly from the retained generation
	require.Equal(t, []byte("v"), cp.TreeByName(testStoreName).Get([]byte("k")))

	// the DB drops that generation at the next reload; the copy's reference keeps it mapped.
	snapshot := cp.TreeByName(testStoreName).snapshot
	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k3", "v3")))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshot())
	require.NoError(t, db.Reload())
	require.Equal(t, []byte("v"), cp.TreeByName(testStoreName).Get([]byte("k")))

	// the last holder unmaps it.
	require.NotNil(t, snapshot.nodesMap)
	require.NoError(t, cp.Close())
	require.Nil(t, snapshot.nodesMap)

	require.NoError(t, db.Close())
}

func TestCopyDuringReload(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshot())

	errs := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 50 && err == nil; i++ {
			err = db.Copy().Close()
		}
		errs <- err
	}()
	for i := 0; i < 50; i++ {
		require.NoError(t, db.Reload())
	}
	require.NoError(t, <-errs)
}

func TestRewriteSnapshotBackgroundReleasesCopy(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	rewriteAndReload := func(key string) {
		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, key, "v")))
		_, err := db.Commit()
		require.NoError(t, err)
		require.NoError(t, db.RewriteSnapshot())
		require.NoError(t, db.Reload())
	}
	rewriteAndReload("k1")
	snapshot := db.TreeByName(testStoreName).snapshot

	// a new version so the background rewrite writes a new snapshot; its clone holds
	// a reference on this generation, and adopting the result retires it.
	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k1b", "v")))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshotBackground())
	for db.snapshotRewriteChan != nil {
		require.NoError(t, db.checkAsyncTasks())
	}

	// the next reload drops the DB's reference, which unmaps it only if the clone released its own.
	rewriteAndReload("k2")
	require.Nil(t, snapshot.nodesMap)
}

func TestCopyRejectsWrites(t *testing.T) {
	copies := []struct {
		name string
		copy func(db *DB) *DB
	}{
		{"Copy", (*DB).Copy},
		{"CopyWithCacheSize", func(db *DB) *DB { return db.CopyWithCacheSize(0) }},
	}
	writes := []struct {
		name  string
		write func(cp *DB) error
	}{
		{"ApplyChangeSets", func(cp *DB) error {
			return cp.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v2"))
		}},
		{"ApplyChangeSet", func(cp *DB) error {
			return cp.ApplyChangeSet(testStoreName, ChangeSet{Pairs: []*KVPair{{Key: []byte("k"), Value: []byte("v2")}}})
		}},
		{"SaveVersion", func(cp *DB) error { _, err := cp.SaveVersion(true); return err }},
		{"Commit", func(cp *DB) error { _, err := cp.Commit(); return err }},
		{"SetInitialVersion", func(cp *DB) error { return cp.SetInitialVersion(100) }},
		{"ApplyUpgrades", func(cp *DB) error { return cp.ApplyUpgrades([]*TreeNameUpgrade{{Name: "new"}}) }},
		{"RewriteSnapshot", func(cp *DB) error { return cp.RewriteSnapshot() }},
		{"RewriteSnapshotBackground", func(cp *DB) error { return cp.RewriteSnapshotBackground() }},
	}
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnly=%v", readOnly), func(t *testing.T) {
			dir := t.TempDir()
			db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}, TestAppChainID)
			require.NoError(t, err)
			require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
			_, err = db.Commit()
			require.NoError(t, err)
			if readOnly {
				require.NoError(t, db.Close())
				db, err = Load(dir, Options{ReadOnly: true}, TestAppChainID)
				require.NoError(t, err)
			}
			defer func() { require.NoError(t, db.Close()) }()
			current, err := os.Readlink(currentPath(dir))
			require.NoError(t, err)

			for _, c := range copies {
				for _, w := range writes {
					t.Run(c.name+"/"+w.name, func(t *testing.T) {
						cp := c.copy(db)
						defer func() { require.NoError(t, cp.Close()) }()
						require.ErrorIs(t, w.write(cp), errReadOnly)
					})
				}
				cp := c.copy(db)
				require.Panics(t, func() { cp.UpdateCommitInfo() })
				require.NoError(t, cp.Close())
			}
			// a rejected write must not swap the live snapshot.
			after, err := os.Readlink(currentPath(dir))
			require.NoError(t, err)
			require.Equal(t, current, after)
			require.Equal(t, int64(1), db.Version())
		})
	}
}

func TestCloseDuringSnapshotPrune(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		db, err := Load(t.TempDir(), Options{
			CreateIfMissing:    true,
			InitialStores:      []string{testStoreName},
			SnapshotKeepRecent: 0,
		}, TestAppChainID)
		require.NoError(t, err)

		for _, changes := range ChangeSets {
			require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
				{Name: testStoreName, Changeset: changes},
			}))
			_, err := db.Commit()
			require.NoError(t, err)
		}

		require.NoError(t, db.RewriteSnapshotBackground())
		for db.snapshotRewriteChan != nil {
			require.NoError(t, db.checkAsyncTasks())
		}

		require.NoError(t, db.Close())
	}
}

func TestCloseDuringSnapshotRewrite(t *testing.T) {
	stores := []string{"a", "b", "c", "d"}
	changeSets := make([]*NamedChangeSet, 0, len(stores))
	for _, name := range stores {
		pairs := make([]*KVPair, 0, 3000)
		for i := 0; i < 3000; i++ {
			pairs = append(pairs, &KVPair{Key: []byte(fmt.Sprintf("k%06d", i)), Value: []byte("v")})
		}
		changeSets = append(changeSets, &NamedChangeSet{Name: name, Changeset: ChangeSet{Pairs: pairs}})
	}

	// Close cancels the rewrite at varying points; it must not unmap the snapshot
	// until every tree's writer has stopped reading it.
	for delay := time.Duration(0); delay < 8*time.Millisecond; delay += time.Millisecond {
		db, err := Load(t.TempDir(), Options{CreateIfMissing: true, InitialStores: stores}, TestAppChainID)
		require.NoError(t, err)
		require.NoError(t, db.ApplyChangeSets(changeSets))
		_, err = db.Commit()
		require.NoError(t, err)
		require.NoError(t, db.RewriteSnapshot())
		require.NoError(t, db.Reload())

		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(stores[0], "k", "v")))
		_, err = db.Commit()
		require.NoError(t, err)
		require.NoError(t, db.RewriteSnapshotBackground())
		time.Sleep(delay)
		require.NoError(t, db.Close())
	}
}

func TestCloseReleasesFinishedSnapshotRewrite(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)

	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshot())

	mtree, err := LoadMultiTree(currentPath(db.dir), db.zeroCopy, db.cacheSize, db.chainId)
	require.NoError(t, err)

	// a rewrite that finished before Close cancels it still hands back its loaded tree
	injectSnapshotRewriteResult(db, mtree)

	require.NoError(t, db.Close())
	// MultiTree.Close nils out t.trees unconditionally, so this is a reliable witness that Close ran.
	require.Nil(t, mtree.trees, "Close must release the tree handed back by a finished rewrite")
}

func TestWAL(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName, "delete"}}, TestAppChainID)
	require.NoError(t, err)

	for _, changes := range ChangeSets {
		cs := []*NamedChangeSet{
			{
				Name:      testStoreName,
				Changeset: changes,
			},
		}
		require.NoError(t, db.ApplyChangeSets(cs))
		_, err := db.Commit()
		require.NoError(t, err)
	}

	require.Equal(t, 2, len(db.lastCommitInfo.StoreInfos))

	require.NoError(t, db.ApplyUpgrades([]*TreeNameUpgrade{
		{
			Name:       "newtest",
			RenameFrom: testStoreName,
		},
		{
			Name:   "delete",
			Delete: true,
		},
	}))
	_, err = db.Commit()
	require.NoError(t, err)

	require.NoError(t, db.Close())

	db, err = Load(dir, Options{}, TestAppChainID)
	require.NoError(t, err)

	require.Equal(t, "newtest", db.lastCommitInfo.StoreInfos[0].Name)
	require.Equal(t, 1, len(db.lastCommitInfo.StoreInfos))
	require.Equal(t, RefHashes[len(RefHashes)-1], db.lastCommitInfo.StoreInfos[0].CommitId.Hash)
}

func mockNameChangeSet(name, key, value string) []*NamedChangeSet {
	return []*NamedChangeSet{
		{
			Name: name,
			Changeset: ChangeSet{
				Pairs: mockKVPairs(key, value),
			},
		},
	}
}

// 0/1 -> v :1
// ...
// 100 -> v: 100
func TestInitialVersion(t *testing.T) {
	name := testStoreName
	name1 := "new"
	name2 := "new2"
	key := "hello"
	value := "world"
	value1 := "world1"
	for _, initialVersion := range []int64{0, 1, 100} {
		dir := t.TempDir()
		db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{name}}, TestAppChainID)
		require.NoError(t, err)
		err = db.SetInitialVersion(initialVersion)
		require.NoError(t, err)
		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(name, key, value)))
		v, err := db.Commit()
		require.NoError(t, err)

		realInitialVersion := max(initialVersion, 1)
		require.Equal(t, realInitialVersion, v)

		// the nodes are created with initial version to be compatible with iavl v1 behavior.
		// with iavl v0, the nodes are created with version 1.
		commitId := db.LastCommitInfo().StoreInfos[0].CommitId
		require.Equal(t, commitId.Hash, HashNode(newLeafNode([]byte(key), []byte(value), uint32(commitId.Version))))

		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(name, key, value1)))
		v, err = db.Commit()
		require.NoError(t, err)
		commitId = db.LastCommitInfo().StoreInfos[0].CommitId
		require.Equal(t, realInitialVersion+1, v)
		require.Equal(t, commitId.Hash, HashNode(newLeafNode([]byte(key), []byte(value1), uint32(commitId.Version))))
		require.NoError(t, db.Close())

		// reload the db, check the contents are the same
		db, err = Load(dir, Options{}, TestAppChainID)
		require.NoError(t, err)
		require.Equal(t, uint32(initialVersion), db.initialVersion)
		require.Equal(t, v, db.Version())
		require.Equal(t, hex.EncodeToString(commitId.Hash), hex.EncodeToString(db.LastCommitInfo().StoreInfos[0].CommitId.Hash))

		// add a new store to a reloaded db
		err = db.ApplyUpgrades([]*TreeNameUpgrade{{Name: name1}})
		require.NoError(t, err)
		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(name1, key, value)))
		v, err = db.Commit()
		require.NoError(t, err)
		require.Equal(t, realInitialVersion+2, v)
		require.Equal(t, 2, len(db.lastCommitInfo.StoreInfos))
		info := db.lastCommitInfo.StoreInfos[0]
		require.Equal(t, name1, info.Name)
		require.Equal(t, v, info.CommitId.Version)
		require.Equal(t, info.CommitId.Hash, HashNode(newLeafNode([]byte(key), []byte(value), uint32(info.CommitId.Version))))

		// test snapshot rewriting and reload
		require.NoError(t, db.RewriteSnapshot())
		require.NoError(t, db.Reload())
		// add new store after snapshot rewriting
		err = db.ApplyUpgrades([]*TreeNameUpgrade{{Name: name2}})
		require.NoError(t, err)
		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(name2, key, value)))
		v, err = db.Commit()
		require.NoError(t, err)
		require.Equal(t, realInitialVersion+3, v)
		require.Equal(t, 3, len(db.lastCommitInfo.StoreInfos))
		info2 := db.lastCommitInfo.StoreInfos[1]
		require.Equal(t, name2, info2.Name)
		require.Equal(t, v, info2.CommitId.Version)
		require.Equal(t, info2.CommitId.Hash, HashNode(newLeafNode([]byte(key), []byte(value), uint32(info2.CommitId.Version))))
	}
}

func TestLoadTornSnapshotZeroMetadata(t *testing.T) {
	baseOpts := Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}
	// fakeSnapshot adds a snapshot dir at version, with a torn metadata file.
	fakeSnapshot := func(t *testing.T, dir string, version int64) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, snapshotName(version)), os.ModePerm))
		require.NoError(t, os.WriteFile(filepath.Join(dir, snapshotName(version), MetadataFileName), nil, 0o600))
	}

	testCases := []struct {
		name     string
		commit   bool
		prepare  func(t *testing.T, dir string)
		loadOpts func(Options) Options
		// garbage replaces the empty torn metadata.
		garbage []byte
		// when set, the recovered DB is not given an initial version again.
		expFirstVersion int64
		// the torn snapshot-0 must stay as it is, and Load fail.
		refused bool
	}{
		{name: "uncommitted genesis is recreated"},
		{
			name: "uncommitted genesis without a WAL is recreated",
			prepare: func(t *testing.T, dir string) {
				t.Helper()
				require.NoError(t, os.RemoveAll(walPath(dir)))
			},
		},
		{name: "a committed db fails", commit: true, refused: true},
		{
			name: "a db with another snapshot fails",
			prepare: func(t *testing.T, dir string) {
				t.Helper()
				fakeSnapshot(t, dir, 5)
			},
			refused: true,
		},
		{
			name: "a db with no snapshot dir fails",
			prepare: func(t *testing.T, dir string) {
				t.Helper()
				// a symlinked snapshot-0 isn't a snapshot dir to traverseSnapshots.
				genesis := filepath.Join(dir, "genesis")
				require.NoError(t, os.Rename(filepath.Join(dir, snapshotName(0)), genesis))
				require.NoError(t, os.Symlink(genesis, filepath.Join(dir, snapshotName(0))))
			},
			refused: true,
		},
		{
			name:    "a garbage metadata file fails",
			garbage: []byte{0xff, 0xff, 0xff},
			refused: true,
		},
		{
			name:            "recreated with the configured initial version",
			loadOpts:        func(o Options) Options { o.InitialVersion = 50; return o },
			expFirstVersion: 50,
		},
		{
			name:     "a load for a target version fails",
			loadOpts: func(o Options) Options { o.TargetVersion = 1; return o },
			refused:  true,
		},
		{
			name:     "a load that may not create the db fails",
			loadOpts: func(o Options) Options { o.CreateIfMissing = false; return o },
			refused:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := Load(dir, baseOpts, TestAppChainID)
			require.NoError(t, err)
			// SetInitialVersion rewrites snapshot-0/__metadata in place.
			require.NoError(t, db.SetInitialVersion(100))
			if tc.commit {
				require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
				_, err = db.Commit()
				require.NoError(t, err)
			}
			require.NoError(t, db.Close())

			// a crash mid-rewrite can leave the file empty, which unmarshals cleanly with no commit info.
			genesisMetadata := filepath.Join(dir, snapshotName(0), MetadataFileName)
			require.NoError(t, os.WriteFile(genesisMetadata, tc.garbage, 0o600))
			if tc.prepare != nil {
				tc.prepare(t, dir)
			}

			loadOpts := baseOpts
			if tc.loadOpts != nil {
				loadOpts = tc.loadOpts(loadOpts)
			}
			db, err = Load(dir, loadOpts, TestAppChainID)
			if tc.refused {
				require.Error(t, err)
				if tc.garbage == nil {
					require.ErrorIs(t, err, errMissingCommitInfo)
				}
				bz, err := os.ReadFile(genesisMetadata)
				require.NoError(t, err)
				require.True(t, bytes.Equal(tc.garbage, bz), "a refused recovery must not rewrite snapshot-0")
				return
			}
			require.NoError(t, err)
			require.Zero(t, db.Version())
			expVersion := tc.expFirstVersion
			if expVersion == 0 {
				// InitChain sets the initial version again on restart.
				require.NoError(t, db.SetInitialVersion(100))
				expVersion = 100
			}
			require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
			v, err := db.Commit()
			require.NoError(t, err)
			require.Equal(t, expVersion, v)
			require.NoError(t, db.Close())

			db, err = Load(dir, baseOpts, TestAppChainID)
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			require.Equal(t, expVersion, db.Version())
		})
	}
}

func TestLoadVersion(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)

	for i, changes := range ChangeSets {
		cs := []*NamedChangeSet{
			{
				Name:      testStoreName,
				Changeset: changes,
			},
		}
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			require.NoError(t, db.ApplyChangeSets(cs))

			// check the root hash
			require.Equal(t, RefHashes[db.Version()], db.WorkingCommitInfo().StoreInfos[0].CommitId.Hash)

			_, err := db.Commit()
			require.NoError(t, err)
		})
	}
	require.NoError(t, db.Close())

	for v, expItems := range ExpectItems {
		if v == 0 {
			continue
		}
		tmp, err := Load(dir, Options{
			TargetVersion: uint32(v),
			ReadOnly:      true,
		}, TestAppChainID)
		require.NoError(t, err)
		require.Equal(t, RefHashes[v-1], tmp.TreeByName(testStoreName).RootHash())
		require.Equal(t, expItems, collectIter(tmp.TreeByName(testStoreName).Iterator(nil, nil, true)))
	}
}

func TestTreeTraverseStateChanges(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName, otherStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	applyAndCommit := func(changeSets []*NamedChangeSet) {
		require.NoError(t, db.ApplyChangeSets(changeSets))
		_, err := db.Commit()
		require.NoError(t, err)
	}

	applyAndCommit([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "bar")}},
	})
	applyAndCommit([]*NamedChangeSet{
		{Name: otherStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("baz", "qux")}},
	})
	applyAndCommit([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "baz")}},
	})

	firstVersion, err := db.FirstVersion()
	require.NoError(t, err)
	require.EqualValues(t, 1, firstVersion)
	starts, err := db.FirstStoreVersions([]string{testStoreName, otherStoreName})
	require.NoError(t, err)
	require.EqualValues(t, 1, starts[testStoreName])
	require.EqualValues(t, 2, starts[otherStoreName])

	tree := db.TreeByName(testStoreName)
	require.NotNil(t, tree)

	var versions []int64
	var changeSets []ChangeSet
	require.NoError(t, tree.TraverseStateChanges(0, 10, func(version int64, cs *ChangeSet) error {
		versions = append(versions, version)
		copied := ChangeSet{}
		for _, pair := range cs.Pairs {
			cp := &KVPair{Delete: pair.Delete}
			if len(pair.Key) > 0 {
				cp.Key = append([]byte(nil), pair.Key...)
			}
			if len(pair.Value) > 0 {
				cp.Value = append([]byte(nil), pair.Value...)
			}
			copied.Pairs = append(copied.Pairs, cp)
		}
		changeSets = append(changeSets, copied)
		return nil
	}))

	require.Equal(t, []int64{1, 2, 3}, versions)
	require.Len(t, changeSets, 3)
	require.Len(t, changeSets[0].Pairs, 1)
	require.Equal(t, []byte("foo"), changeSets[0].Pairs[0].Key)
	require.Equal(t, []byte("bar"), changeSets[0].Pairs[0].Value)
	require.Len(t, changeSets[1].Pairs, 0)
	require.Len(t, changeSets[2].Pairs, 1)
	require.Equal(t, []byte("foo"), changeSets[2].Pairs[0].Key)
	require.Equal(t, []byte("baz"), changeSets[2].Pairs[0].Value)
}

func TestTraverseStateChangesEndVersionLatest(t *testing.T) {
	// endVersion == 0 ("to latest") must not be rejected by the reversed-range guard.
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	applyAndCommit := func(changeSets []*NamedChangeSet) {
		require.NoError(t, db.ApplyChangeSets(changeSets))
		_, err := db.Commit()
		require.NoError(t, err)
	}
	applyAndCommit([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "bar")}},
	})
	applyAndCommit([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "baz")}},
	})
	applyAndCommit([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "qux")}},
	})

	tree := db.TreeByName(testStoreName)
	require.NotNil(t, tree)

	var versions []int64
	require.NoError(t, tree.TraverseStateChanges(1, 0, func(version int64, cs *ChangeSet) error {
		versions = append(versions, version)
		return nil
	}))
	require.Equal(t, []int64{1, 2, 3}, versions, "endVersion=0 must traverse through the latest version")

	// A negative endVersion is invalid and must return an error.
	err = tree.TraverseStateChanges(1, -1, func(version int64, cs *ChangeSet) error {
		return nil
	})
	require.Error(t, err, "negative endVersion must return an error")
}

func TestTraverseStateChangesWithoutWAL(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)

	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "bar")}},
	}))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshot())
	require.NoError(t, db.Close())

	walDir := filepath.Join(dir, "wal")
	require.NoError(t, os.RemoveAll(walDir))
	require.NoError(t, os.MkdirAll(walDir, os.ModePerm))

	readonly, err := Load(dir, Options{ReadOnly: true}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, readonly.Close()) }()

	tree := readonly.TreeByName(testStoreName)
	require.NotNil(t, tree)

	err = tree.TraverseStateChanges(1, 1, func(version int64, cs *ChangeSet) error {
		return nil
	})
	require.NoError(t, err)
}

func TestCatchupWALNegativeEndVersion(t *testing.T) {
	// endVersion < 0 is invalid and must be rejected, not silently treated as latest.
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "bar")}},
	}))
	_, err = db.Commit()
	require.NoError(t, err)

	require.Error(t, db.catchupWAL(db.walReader, -1), "negative endVersion must return an error")
}

// corruptTrailingWALEntry returns the version the corrupt entry pretends to be, so
// callers can keep lastCommitInfo consistent with the wal's reported committed version.
func corruptTrailingWALEntry(t *testing.T, db *DB) int64 {
	t.Helper()
	// the async writer would otherwise race it for the next index.
	require.NoError(t, db.WaitAsyncCommit())

	lastIndex, err := db.walReader.LastIndex()
	require.NoError(t, err)

	corruptIndex := lastIndex + 1
	// carries an invalid protobuf wire type (field 13, wire type 6, both undefined),
	// so WALEntry.Unmarshal reliably rejects it as corrupt.
	var batch wal.Batch
	batch.Write(corruptIndex, []byte("not a valid WALEntry"))
	require.NoError(t, db.walWriter.WriteBatch(&batch))

	return walVersion(corruptIndex, db.initialVersion)
}

// Scoped to dir so descriptors that other tests open or close can't skew the count.
func countOpenFDsUnder(t *testing.T, dir string) int {
	t.Helper()

	var files []*syscall.Stat_t
	require.NoError(t, filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		files = append(files, info.Sys().(*syscall.Stat_t))
		return nil
	}))

	fdDir, err := os.Open("/dev/fd")
	if err != nil {
		t.Skipf("cannot list open file descriptors: %v", err)
	}
	names, err := fdDir.Readdirnames(-1)
	require.NoError(t, errors.Join(err, fdDir.Close()))

	count := 0
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		require.NoError(t, err)

		// fstat, not stat on /dev/fd/N: on macOS that reports the fd filesystem's device.
		// Fails for the listing's own descriptor, which is closed by now.
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) != nil {
			continue
		}
		if slices.ContainsFunc(files, func(f *syscall.Stat_t) bool { return f.Dev == st.Dev && f.Ino == st.Ino }) {
			count++
		}
	}
	return count
}

// injectSnapshotRewriteResult stubs a completed background snapshot rewrite, so
// callers can drive checkBackgroundSnapshotRewrite without a real goroutine.
func injectSnapshotRewriteResult(db *DB, mtree *MultiTree) {
	ch := make(chan snapshotResult, 1)
	ch <- snapshotResult{mtree: mtree}
	db.snapshotRewriteChan = ch
	db.snapshotRewriteCancel = func() {}
}

func TestCheckBackgroundSnapshotRewriteClosesMTreeOnCatchupFailure(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "bar")}},
	}))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.RewriteSnapshot())
	// the async writer must land its entry first, or the corrupt one takes its index.
	require.NoError(t, db.WaitAsyncCommit())

	corruptVersion := corruptTrailingWALEntry(t, db)
	// the corrupt entry bypassed Commit, so nudge lastCommitInfo to match the wal's
	// reported version or checkBackgroundSnapshotRewrite's wait loop spins forever.
	db.lastCommitInfo.Version = corruptVersion

	mtree, err := LoadMultiTree(currentPath(db.dir), db.zeroCopy, db.cacheSize, db.chainId)
	require.NoError(t, err)

	injectSnapshotRewriteResult(db, mtree)

	err = db.checkBackgroundSnapshotRewrite()
	require.Error(t, err, "catchup failure must be propagated")

	// MultiTree.Close nils out t.trees unconditionally, so this is a reliable witness that Close ran.
	require.Nil(t, mtree.trees, "mtree must be closed on catchup failure, not leaked")
}

func TestRewriteSnapshotBackgroundClosesMTreeOnCatchupFailure(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("foo", "bar")}},
	}))
	_, err = db.Commit()
	require.NoError(t, err)
	// the async writer must land its entry first, or the corrupt one takes its index.
	require.NoError(t, db.WaitAsyncCommit())

	corruptTrailingWALEntry(t, db)

	require.NoError(t, db.RewriteSnapshotBackground())

	select {
	case result := <-db.snapshotRewriteChan:
		require.Error(t, result.err, "background catchup failure must be reported")
		require.Nil(t, result.mtree, "no tree handed back on failure, so no way to leak it via the result")
		db.snapshotRewriteChan = nil
		db.snapshotRewriteCancel = nil
	case <-time.After(5 * time.Second):
		db.snapshotRewriteCancel()
		t.Fatal("timed out waiting for background snapshot rewrite result: goroutine likely hung")
	}
}

func TestRewriteSnapshotBackgroundKeepsCurrentWhenTreeWritePanics(t *testing.T) {
	dir := t.TempDir()
	logger := &recordingLogger{}
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{test1StoreName, test2StoreName},
		Logger:          logger,
	}, TestAppChainID)
	require.NoError(t, err)

	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(test1StoreName, "k", "v")))
	rewriteVersion, err := db.Commit()
	require.NoError(t, err)
	current, err := os.Readlink(currentPath(dir))
	require.NoError(t, err)

	// A persisted node without a snapshot makes writeRecursive panic. The rewrite's
	// copy keeps it; the live tree gets its root back so Commit can still hash it.
	tree := db.TreeByName(test2StoreName)
	root := tree.root
	tree.root = PersistedNode{}
	require.NoError(t, db.RewriteSnapshotBackground())
	tree.root = root

	// bounded so a rewrite that never reports back fails the test instead of hanging it.
	deadline := time.Now().Add(10 * time.Second)
	for db.snapshotRewriteChan != nil {
		require.True(t, time.Now().Before(deadline), "background rewrite never reported back")
		_, err = db.Commit()
		require.NoError(t, err)
		time.Sleep(time.Millisecond)
	}
	require.Contains(t, logger.Errors(), "failed to rewrite snapshot")

	newCurrent, err := os.Readlink(currentPath(dir))
	require.NoError(t, err)
	require.Equal(t, current, newCurrent)
	require.NoDirExists(t, filepath.Join(dir, snapshotName(rewriteVersion)))
	require.NoDirExists(t, filepath.Join(dir, snapshotName(rewriteVersion)+TmpSuffix))

	require.NoError(t, db.Close())
	db, err = Load(dir, Options{}, TestAppChainID)
	require.NoError(t, err)
	require.Equal(t, []byte("v"), db.TreeByName(test1StoreName).Get([]byte("k")))
	require.NoError(t, db.Close())
}

func TestZeroCopy(t *testing.T) {
	db, err := Load(t.TempDir(), Options{InitialStores: []string{testStoreName, test2StoreName}, CreateIfMissing: true, ZeroCopy: true}, TestAppChainID)
	require.NoError(t, err)
	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSets[0]},
	}))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, errors.Join(
		db.RewriteSnapshot(),
		db.Reload(),
	))

	// the test tree's root hash will reference the zero-copy value
	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: test2StoreName, Changeset: ChangeSets[0]},
	}))
	_, err = db.Commit()
	require.NoError(t, err)

	commitInfo := *db.LastCommitInfo()

	value := db.TreeByName(testStoreName).Get([]byte("hello"))
	require.Equal(t, []byte("world"), value)

	db.SetZeroCopy(false)
	valueCloned := db.TreeByName(testStoreName).Get([]byte("hello"))
	require.Equal(t, []byte("world"), valueCloned)

	_ = commitInfo.StoreInfos[0].CommitId.Hash[0]

	require.NoError(t, db.Close())

	require.Equal(t, []byte("world"), valueCloned)

	// accessing the zero-copy value after the db is closed triggers segment fault.
	// reset global panic on fault setting after function finished
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	require.Panics(t, func() {
		require.Equal(t, []byte("world"), value)
	})

	// it's ok to access after db closed
	_ = commitInfo.StoreInfos[0].CommitId.Hash[0]
}

func TestWalIndexConversion(t *testing.T) {
	testCases := []struct {
		index          uint64
		version        int64
		initialVersion uint32
	}{
		{1, 1, 0},
		{1, 1, 1},
		{1, 10, 10},
		{2, 11, 10},
	}
	for _, tc := range testCases {
		require.Equal(t, tc.index, walIndex(tc.version, tc.initialVersion))
		require.Equal(t, tc.version, walVersion(tc.index, tc.initialVersion))
	}
}

func TestEmptyValue(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{InitialStores: []string{testStoreName}, CreateIfMissing: true, ZeroCopy: true}, TestAppChainID)
	require.NoError(t, err)

	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{
			Pairs: []*KVPair{
				{Key: []byte("hello1"), Value: []byte("")},
				{Key: []byte("hello2"), Value: []byte("")},
				{Key: []byte("hello3"), Value: []byte("")},
			},
		}},
	}))
	_, err = db.Commit()
	require.NoError(t, err)

	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{
			Pairs: []*KVPair{{Key: []byte("hello1"), Delete: true}},
		}},
	}))
	version, err := db.Commit()
	require.NoError(t, err)

	require.NoError(t, db.Close())

	db, err = Load(dir, Options{ZeroCopy: true}, TestAppChainID)
	require.NoError(t, err)
	require.Equal(t, version, db.Version())
}

func TestInvalidOptions(t *testing.T) {
	dir := t.TempDir()

	_, err := Load(dir, Options{ReadOnly: true}, TestAppChainID)
	require.Error(t, err)

	_, err = Load(dir, Options{ReadOnly: true, CreateIfMissing: true}, TestAppChainID)
	require.Error(t, err)

	db, err := Load(dir, Options{CreateIfMissing: true}, TestAppChainID)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = Load(dir, Options{LoadForOverwriting: true, ReadOnly: true}, TestAppChainID)
	require.Error(t, err)

	_, err = Load(dir, Options{ReadOnly: true}, TestAppChainID)
	require.NoError(t, err)
}

func TestExclusiveLock(t *testing.T) {
	// a leaked *os.File's finalizer would close its fd and hide the leak from the count.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	dir := t.TempDir()

	db, err := Load(dir, Options{CreateIfMissing: true}, TestAppChainID)
	require.NoError(t, err)
	// stands in for the open writer's in-flight link update.
	require.NoError(t, os.Symlink(snapshotName(0), currentTmpPath(dir)))

	fdsBefore := countOpenFDsUnder(t, dir)
	_, err = Load(dir, Options{}, TestAppChainID)
	require.ErrorIs(t, err, filelock.ErrLocked)
	require.Equal(t, fdsBefore, countOpenFDsUnder(t, dir), "a failed lock attempt must close the lock file")

	// closing the failed attempt's lock file must not release the open DB's lock.
	_, err = Load(dir, Options{}, TestAppChainID)
	require.ErrorIs(t, err, filelock.ErrLocked)

	roDB, err := Load(dir, Options{ReadOnly: true}, TestAppChainID)
	require.NoError(t, err)
	require.NoError(t, roDB.Close())
	_, err = os.Lstat(currentTmpPath(dir))
	require.NoError(t, err, "only the lock holder may remove the tmp current link")

	require.NoError(t, db.Close())

	db, err = Load(dir, Options{}, TestAppChainID)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = os.Lstat(currentTmpPath(dir))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestFastCommit(t *testing.T) {
	dir := t.TempDir()

	db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}, SnapshotInterval: 3, AsyncCommitBuffer: 10}, TestAppChainID)
	require.NoError(t, err)

	cs := ChangeSet{
		Pairs: []*KVPair{
			{Key: []byte("hello1"), Value: make([]byte, 1024*1024)},
		},
	}

	// the bug reproduce when the wal writing is slower than commit, that happens when wal segment is full and create a new one, the wal writing will slow down a little bit,
	// segment size is 20m, each change set is 1m, so we need a bit more than 20 commits to reproduce.
	for i := 0; i < 30; i++ {
		require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{{Name: testStoreName, Changeset: cs}}))
		_, err := db.Commit()
		require.NoError(t, err)
	}

	<-db.snapshotRewriteChan
	require.NoError(t, db.Close())
}

func TestRepeatedApplyChangeSet(t *testing.T) {
	db, err := Load(t.TempDir(), Options{CreateIfMissing: true, InitialStores: []string{test1StoreName, test2StoreName}, SnapshotInterval: 3, AsyncCommitBuffer: 10}, TestAppChainID)
	require.NoError(t, err)

	err = db.ApplyChangeSets([]*NamedChangeSet{
		{Name: test1StoreName, Changeset: ChangeSet{
			Pairs: []*KVPair{
				{Key: []byte("hello1"), Value: []byte("world1")},
			},
		}},
		{Name: test2StoreName, Changeset: ChangeSet{
			Pairs: []*KVPair{
				{Key: []byte("hello2"), Value: []byte("world2")},
			},
		}},
	})
	require.NoError(t, err)

	err = db.ApplyChangeSets([]*NamedChangeSet{{Name: test1StoreName}})
	require.NoError(t, err)

	err = db.ApplyChangeSet(test1StoreName, ChangeSet{
		Pairs: []*KVPair{
			{Key: []byte("hello2"), Value: []byte("world2")},
		},
	})
	require.NoError(t, err)

	_, err = db.Commit()
	require.NoError(t, err)

	err = db.ApplyChangeSet(test1StoreName, ChangeSet{
		Pairs: []*KVPair{
			{Key: []byte("hello2"), Value: []byte("world2")},
		},
	})
	require.NoError(t, err)
	err = db.ApplyChangeSet(test2StoreName, ChangeSet{
		Pairs: []*KVPair{
			{Key: []byte("hello2"), Value: []byte("world2")},
		},
	})
	require.NoError(t, err)

	err = db.ApplyChangeSet(test1StoreName, ChangeSet{
		Pairs: []*KVPair{
			{Key: []byte("hello2"), Value: []byte("world2")},
		},
	})
	require.NoError(t, err)
	err = db.ApplyChangeSet(test2StoreName, ChangeSet{
		Pairs: []*KVPair{
			{Key: []byte("hello2"), Value: []byte("world2")},
		},
	})
	require.NoError(t, err)
}

func TestInsertPendingChangeSetKeepsOldEntryAfterCacheMiss(t *testing.T) {
	db := &DB{}
	original := &NamedChangeSet{
		Name: "bank",
		Changeset: ChangeSet{
			Pairs: []*KVPair{{Key: []byte("k1"), Value: []byte("v1")}},
		},
	}
	db.insertPendingChangeSet(original)

	// simulate the cached map being dropped while the pending log is still populated
	db.cachedPendingChangesets = nil

	newer := &NamedChangeSet{
		Name: "bank",
		Changeset: ChangeSet{
			Pairs: []*KVPair{{Key: []byte("k2"), Value: []byte("v2")}},
		},
	}
	db.insertPendingChangeSet(newer)

	require.Equal(t, newer, db.pendingLog.Changesets[0])
	require.Equal(t, original, db.pendingLog.Changesets[1])

	// rebuilding the cache must pick the oldest entry so that subsequent merges
	// keep appending to the original change set instead of creating new copies.
	db.cachedPendingChangesets = nil
	db.rebuildPendingChangesetMap(db.pendingLog.Changesets)

	require.Same(t, original, db.cachedPendingChangesets["bank"])
}

func TestIdempotentWrite(t *testing.T) {
	for _, asyncCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("asyncCommit=%v", asyncCommit), func(t *testing.T) {
			testIdempotentWrite(t, asyncCommit)
		})
	}
}

func testIdempotentWrite(t *testing.T, asyncCommit bool) {
	t.Helper()
	dir := t.TempDir()

	asyncCommitBuffer := -1
	if asyncCommit {
		asyncCommitBuffer = 10
	}

	db, err := Load(dir, Options{
		CreateIfMissing:   true,
		InitialStores:     []string{test1StoreName, test2StoreName},
		AsyncCommitBuffer: asyncCommitBuffer,
	}, TestAppChainID)
	require.NoError(t, err)

	// generate some data into db
	var changes [][]*NamedChangeSet
	for i := 0; i < 10; i++ {
		cs := []*NamedChangeSet{
			{
				Name:      test1StoreName,
				Changeset: ChangeSet{Pairs: mockKVPairs("hello", fmt.Sprintf("world%d", i))},
			},
			{
				Name:      test2StoreName,
				Changeset: ChangeSet{Pairs: mockKVPairs("hello", fmt.Sprintf("world%d", i))},
			},
		}
		changes = append(changes, cs)
	}

	for _, cs := range changes {
		require.NoError(t, db.ApplyChangeSets(cs))
		_, err := db.Commit()
		require.NoError(t, err)
	}

	commitInfo := *db.LastCommitInfo()
	require.NoError(t, db.Close())

	// reload db from disk at an intermediate version
	db, err = Load(dir, Options{TargetVersion: 5}, TestAppChainID)
	require.NoError(t, err)

	// replay some random writes to reach same version
	for i := 0; i < 5; i++ {
		require.NoError(t, db.ApplyChangeSets(changes[i+5]))
		_, err := db.Commit()
		require.NoError(t, err)
	}

	// it should reach same result
	require.Equal(t, commitInfo, *db.LastCommitInfo())

	require.NoError(t, db.Close())

	// reload db again, it should reach same result
	db, err = Load(dir, Options{}, TestAppChainID)
	require.NoError(t, err)
	require.Equal(t, commitInfo, *db.LastCommitInfo())
}

// TestEarliestVersion verifies that EarliestVersion returns the earliest
// retained snapshot version (not the WAL FirstVersion), and that the cache
// is refreshed by pruneSnapshots, also for existing copies.
func TestEarliestVersion(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing:    true,
		InitialStores:      []string{testStoreName},
		SnapshotKeepRecent: 1,
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	// commit and snapshot 3 versions: snapshot-1, snapshot-2, snapshot-3
	// (snapshot-0 also exists from initEmptyDB).
	for i := 0; i < 3; i++ {
		require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
			{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs(fmt.Sprintf("k%d", i), "v")}},
		}))
		_, err := db.Commit()
		require.NoError(t, err)
		require.NoError(t, db.RewriteSnapshot())
		require.NoError(t, db.Reload())
	}
	// the prune's TruncateFront must not run ahead of the async writer.
	require.NoError(t, db.WaitAsyncCommit())

	// a copy published before the prune must not keep reporting a pruned version.
	cp := db.CopyWithCacheSize(0)
	defer func() { require.NoError(t, cp.Close()) }()

	// trigger prune; it spawns a goroutine guarded by pruneSnapshotLock.
	db.pruneSnapshots()
	// Lock acquisition blocks until the prune goroutine releases; nothing
	// executes inside — the synchronization IS the point.
	db.pruneSnapshotLock.Lock()
	db.pruneSnapshotLock.Unlock() //nolint:staticcheck // empty section intentional: Lock blocks until prune goroutine finishes

	// snapshotKeepRecent=1 + current means snapshots at versions 2 and 3 are
	// retained; snapshot-0 and snapshot-1 are pruned.
	earliest, err := db.EarliestVersion()
	require.NoError(t, err)
	require.EqualValues(t, 2, earliest, "earliest snapshot should be version 2")

	// pruneSnapshots populated the cache directly; readers should hit the
	// cache without a directory scan.
	require.EqualValues(t, 2, db.earliestSnapshotCache.Load(),
		"cache should be populated by pruneSnapshots, not lazy-load")

	cpEarliest, err := cp.EarliestVersion()
	require.NoError(t, err)
	require.Equal(t, earliest, cpEarliest)

	// WAL is truncated past the earliest snapshot, so FirstVersion (WAL-based)
	// must be strictly later than EarliestVersion.
	walFirst, err := db.FirstVersion()
	require.NoError(t, err)
	require.Greater(t, walFirst, earliest,
		"WAL first version must be past the earliest retained snapshot")

	// cached value is reused on a second call.
	earliest2, err := db.EarliestVersion()
	require.NoError(t, err)
	require.Equal(t, earliest, earliest2)
}

func TestEarliestVersionCachesGenesisMarker(t *testing.T) {
	testCases := []struct {
		name       string
		keepRecent uint32
		// cache and earliest version after the first background rewrite and prune
		wantCache    int64
		wantEarliest int64
	}{
		{name: "snapshot-0 pruned", keepRecent: 0, wantCache: 102, wantEarliest: 102},
		// a zero cache here would force a snapshot dir rescan after every prune
		{name: "snapshot-0 kept", keepRecent: 1, wantCache: earliestIsGenesis, wantEarliest: 100},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := Load(t.TempDir(), Options{
				CreateIfMissing:    true,
				InitialStores:      []string{testStoreName},
				SnapshotKeepRecent: tc.keepRecent,
			}, TestAppChainID)
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()

			// Only the genesis placeholder snapshot-0 exists, so EarliestVersion
			// falls back to initialVersion.
			fallback, err := db.EarliestVersion()
			require.NoError(t, err)
			require.EqualValues(t, 1, fallback)
			// The genesis-only state must still be cached: a miss costs a directory scan.
			require.EqualValues(t, earliestIsGenesis, db.earliestSnapshotCache.Load())

			// InitChain sets the initial version after the store is loaded; a cached
			// fallback value would keep reporting 1 here.
			require.NoError(t, db.SetInitialVersion(100))
			got, err := db.EarliestVersion()
			require.NoError(t, err)
			require.EqualValues(t, 100, got)

			for i := 0; i < 3; i++ {
				require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", fmt.Sprintf("v%d", i))))
				_, err = db.Commit()
				require.NoError(t, err)
			}
			require.NoError(t, db.RewriteSnapshotBackground())
			for db.snapshotRewriteChan != nil {
				require.NoError(t, db.checkAsyncTasks())
			}
			waitPrune(db)

			require.Equal(t, tc.wantCache, db.earliestSnapshotCache.Load())
			got, err = db.EarliestVersion()
			require.NoError(t, err)
			require.Equal(t, tc.wantEarliest, got)
		})
	}
}

func TestEarliestVersionDuringSetInitialVersion(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	stop := make(chan struct{})
	errs := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				errs <- nil
				return
			default:
			}
			if _, err := db.EarliestVersion(); err != nil {
				errs <- err
				return
			}
		}
	}()
	const lastVersion = 119
	for v := int64(100); v <= lastVersion; v++ {
		require.NoError(t, db.SetInitialVersion(v))
	}
	close(stop)
	require.NoError(t, <-errs)

	got, err := db.EarliestVersion()
	require.NoError(t, err)
	require.EqualValues(t, lastVersion, got)
}

func TestCacheEarliestVersionKeepsAPrunedValue(t *testing.T) {
	db := &DB{earliestSnapshotCache: new(atomic.Int64)}
	// a prune stored 5 while a scan that saw snapshot 2 was in flight.
	db.earliestSnapshotCache.Store(5)
	db.cacheEarliestVersion(2)
	require.EqualValues(t, 5, db.earliestSnapshotCache.Load())

	db.earliestSnapshotCache.Store(0)
	db.cacheEarliestVersion(2)
	require.EqualValues(t, 2, db.earliestSnapshotCache.Load())
}

// TestEarliestVersionUnpruned verifies that EarliestVersion does not report
// height 0 for unpruned stores that still have snapshot-0 on disk.
func TestEarliestVersionUnpruned(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
		// no SnapshotKeepRecent set → nothing pruned
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	// Commit a few versions without pruning; snapshot-0 stays on disk.
	for i := 0; i < 3; i++ {
		require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
			{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs(fmt.Sprintf("k%d", i), "v")}},
		}))
		_, err := db.Commit()
		require.NoError(t, err)
		require.NoError(t, db.RewriteSnapshot())
		require.NoError(t, db.Reload())
	}

	earliest, err := db.EarliestVersion()
	require.NoError(t, err)
	require.Greater(t, earliest, int64(0), "EarliestVersion must not report height 0 for unpruned store")
}

// recordingLogger captures Error() calls so tests can assert on prune
// failure/success behavior without depending on log output formatting.
type recordingLogger struct {
	mu     sync.Mutex
	errors []string
}

func (l *recordingLogger) Debug(string, ...interface{}) {}
func (l *recordingLogger) Info(string, ...interface{})  {}

func (l *recordingLogger) Error(msg string, _ ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, msg)
}

func (l *recordingLogger) Errors() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.errors...)
}

// waitPrune blocks until any in-flight pruneSnapshots goroutine has finished,
// by acquiring and releasing the lock it holds for its duration.
func waitPrune(db *DB) {
	db.pruneSnapshotLock.Lock()
	db.pruneSnapshotLock.Unlock() //nolint:staticcheck // empty section intentional: Lock blocks until prune goroutine finishes
}

type blockingLogger struct {
	Logger
	msg              string
	once             sync.Once
	reached, unblock chan struct{}
}

func (l *blockingLogger) Info(msg string, _ ...interface{}) {
	if msg == l.msg {
		l.once.Do(func() {
			close(l.reached)
			<-l.unblock
		})
	}
}

func TestEarliestVersionAdvancesBeforeSnapshotsAreDeleted(t *testing.T) {
	testCases := []struct {
		name        string
		duringPrune func(t *testing.T, dir string)
	}{
		{"prune succeeds", func(*testing.T, string) {}},
		{"no snapshot found after the prune", removeSnapshots},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logger := &blockingLogger{Logger: NewNopLogger(), msg: "prune snapshot", reached: make(chan struct{}), unblock: make(chan struct{})}
			unblock := sync.OnceFunc(func() { close(logger.unblock) })
			db, err := Load(t.TempDir(), Options{
				CreateIfMissing:    true,
				InitialStores:      []string{testStoreName},
				SnapshotKeepRecent: 1,
				Logger:             logger,
			}, TestAppChainID)
			require.NoError(t, err)
			defer func() {
				unblock() // Close waits for the prune
				require.NoError(t, db.Close())
			}()
			for range 3 {
				_, err := db.Commit()
				require.NoError(t, err)
				require.NoError(t, db.RewriteSnapshot())
				require.NoError(t, db.Reload())
			}
			require.NoError(t, db.WaitAsyncCommit())
			before, err := db.EarliestVersion()
			require.NoError(t, err)
			require.EqualValues(t, 1, before)

			db.pruneSnapshots()
			select {
			case <-logger.reached:
			case <-time.After(10 * time.Second):
				require.Fail(t, "the prune must reach its first deletion")
			}

			during, err := db.EarliestVersion()
			require.NoError(t, err)
			require.EqualValues(t, 2, during, "a height whose snapshot is being deleted must already be out of range")
			tc.duringPrune(t, db.dir)
			unblock()
			waitPrune(db)
			after, err := db.EarliestVersion()
			require.NoError(t, err)
			require.Equal(t, during, after)
		})
	}
}

func removeSnapshots(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() && isSnapshotName(e.Name()) {
			require.NoError(t, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	_, err = firstSnapshotVersion(dir)
	require.Error(t, err)
}

func TestPruneSnapshotsFirstSnapshotVersionError(t *testing.T) {
	logger := &recordingLogger{}
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
		Logger:          logger,
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	// initialVersion > 1 so the old buggy code would drive walIndex(1, 100)
	// into underflow instead of a harmless no-op.
	require.NoError(t, db.SetInitialVersion(100))
	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("k", "v")}},
	}))
	_, err = db.Commit()
	require.NoError(t, err)

	removeSnapshots(t, db.dir)

	db.pruneSnapshots()
	waitPrune(db)

	errs := logger.Errors()
	require.Contains(t, errs, "failed to find first snapshot")
	// the truncation path must not have been reached with the bogus zero value.
	require.NotContains(t, errs, "failed to truncate wal")
}

func TestPruneSnapshotsInitialVersionUnderflowGuard(t *testing.T) {
	// sanity-check that walIndex(1, 100) itself underflows, confirming the
	// guard in pruneSnapshots is actually needed for this scenario.
	require.Greater(t, walIndex(1, 100), uint64(1<<62),
		"walIndex(1, 100) is expected to underflow without the guard")

	logger := &recordingLogger{}
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
		Logger:          logger,
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	require.NoError(t, db.SetInitialVersion(100))
	require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
		{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs("k", "v")}},
	}))
	v, err := db.Commit()
	require.NoError(t, err)
	require.EqualValues(t, 100, v)
	// the default async writer may not have written the entry yet.
	require.NoError(t, db.WaitAsyncCommit())

	// snapshot-0 (the genesis placeholder) is still on disk; no snapshot has
	// been rewritten at or after initialVersion yet, so earliestVersion stays 0.
	earliest, err := firstSnapshotVersion(db.dir)
	require.NoError(t, err)
	require.EqualValues(t, 0, earliest)

	db.pruneSnapshots()
	waitPrune(db)

	require.NotContains(t, logger.Errors(), "failed to truncate wal",
		"guard must skip truncation instead of calling TruncateFront with an underflowed index")

	// the WAL must be untouched: commits made before the guarded prune are
	// still readable, proving no destructive truncation happened.
	firstVersion, err := db.FirstVersion()
	require.NoError(t, err)
	require.EqualValues(t, 100, firstVersion)
}

// Lowers RLIMIT_NOFILE so a leaked fd per call would exhaust it quickly.
func TestGetLatestVersionClosesWAL(t *testing.T) {
	dir := t.TempDir()

	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)

	for i := 0; i < 3; i++ {
		require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
			{Name: testStoreName, Changeset: ChangeSet{Pairs: mockKVPairs(fmt.Sprintf("k%d", i), "v")}},
		}))
		_, err := db.Commit()
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	var oldLimit syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &oldLimit))
	defer func() {
		require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &oldLimit))
	}()

	const lowLimit = 64
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: lowLimit, Max: oldLimit.Max}))

	// Well beyond lowLimit, so a leaked fd would surface as failures.
	const iterations = lowLimit * 4
	for i := 0; i < iterations; i++ {
		version, err := GetLatestVersion(dir)
		require.NoError(t, err)
		require.EqualValues(t, 3, version)
	}
}

func TestLoadAndSnapshotWritesLeaveNoGoroutines(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}, TestAppChainID)
	require.NoError(t, err)
	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
	_, err = db.Commit()
	require.NoError(t, err)
	require.NoError(t, db.Close())

	testCases := []struct {
		name  string
		cycle func(t *testing.T)
	}{
		{
			// rootmulti opens and closes a read-only DB on every historical-height cache miss.
			name: "read-only load",
			cycle: func(t *testing.T) {
				t.Helper()
				db, err := Load(dir, Options{ReadOnly: true}, TestAppChainID)
				require.NoError(t, err)
				require.NoError(t, db.Close())
			},
		},
		{
			// creating a db writes the genesis snapshot in initEmptyDB.
			name: "new db",
			cycle: func(t *testing.T) {
				t.Helper()
				db, err := Load(t.TempDir(), Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}, TestAppChainID)
				require.NoError(t, err)
				require.NoError(t, db.Close())
			},
		},
		{
			name: "writable load with snapshot writes",
			cycle: func(t *testing.T) {
				t.Helper()
				db, err := Load(dir, Options{SnapshotWriterLimit: 2}, TestAppChainID)
				require.NoError(t, err)
				require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
				_, err = db.Commit()
				require.NoError(t, err)
				require.NoError(t, db.RewriteSnapshot())
				cp := db.Copy()
				require.Equal(t, 2, cp.snapshotWriterLimit)
				require.NoError(t, cp.WriteSnapshot(t.TempDir()))
				require.NoError(t, cp.Close())
				require.NoError(t, db.Close())
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			for i := 0; i < 20; i++ {
				tc.cycle(t)
			}
			// slack for testify's polling goroutine and the WAL writer goroutine still exiting; a leak adds at least one per cycle.
			require.Eventually(t, func() bool { return runtime.NumGoroutine() <= before+5 },
				time.Second, 10*time.Millisecond, "goroutines before the cycles: %d", before)
		})
	}
}

func TestClosedDB(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnly=%v", readOnly), func(t *testing.T) {
			dir := t.TempDir()
			db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}, TestAppChainID)
			require.NoError(t, err)
			if readOnly {
				require.NoError(t, db.Close())
				db, err = Load(dir, Options{ReadOnly: true}, TestAppChainID)
				require.NoError(t, err)
			}

			require.NoError(t, db.Close())
			_, err = db.CommittedVersion()
			require.ErrorIs(t, err, wal.ErrClosed)
			require.NoError(t, db.Close())
		})
	}
}

func TestGetLatestVersionWithEmptyWAL(t *testing.T) {
	testCases := []struct {
		name       string
		malleate   func(t *testing.T, dir string)
		expVersion int64
	}{
		{
			// a state-sync restore leaves a snapshot and no wal entries.
			name: "snapshot without wal entries",
			malleate: func(t *testing.T, dir string) {
				t.Helper()
				db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}, TestAppChainID)
				require.NoError(t, err)
				for i := 0; i < 3; i++ {
					require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, fmt.Sprintf("k%d", i), "v")))
					_, err := db.Commit()
					require.NoError(t, err)
				}
				require.NoError(t, db.RewriteSnapshot())
				require.NoError(t, db.Close())
				require.NoError(t, os.RemoveAll(walPath(dir)))
			},
			expVersion: 3,
		},
		{
			name: "nothing committed with initial version above 1",
			malleate: func(t *testing.T, dir string) {
				t.Helper()
				db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}, InitialVersion: 100}, TestAppChainID)
				require.NoError(t, err)
				require.NoError(t, db.Close())
			},
			expVersion: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.malleate(t, dir)

			version, err := GetLatestVersion(dir)
			require.NoError(t, err)
			require.Equal(t, tc.expVersion, version)
		})
	}
}

const (
	simulatedWALWriteErr = "simulated wal write failure"
	simulatedLatchedErr  = "simulated latched wal error"
	walTimeoutErr        = "timed out waiting for wal to catch up"
)

type failingWriteWAL struct {
	writeAheadLog
}

func (failingWriteWAL) WriteBatch(*wal.Batch) error {
	return errors.New(simulatedWALWriteErr)
}

type gatedWriteWAL struct {
	writeAheadLog
	release <-chan struct{}
}

func (w gatedWriteWAL) WriteBatch(b *wal.Batch) error {
	<-w.release
	return w.writeAheadLog.WriteBatch(b)
}

// advancingWAL's last index grows by one every step, from start.
type advancingWAL struct {
	walReader
	start time.Time
	step  time.Duration
}

func (w advancingWAL) LastIndex() (uint64, error) {
	return 1 + uint64(time.Since(w.start)/w.step), nil
}

type emptyWAL struct{ walReader }

func (emptyWAL) LastIndex() (uint64, error) { return 0, nil }

func lockAndWaitCommittedVersion(db *DB, version int64) error {
	db.mtx.Lock()
	defer db.mtx.Unlock()
	return db.waitCommittedVersion(version)
}

type WALWaitTestSuite struct {
	suite.Suite
}

func TestWALWaitTestSuite(t *testing.T) {
	suite.Run(t, new(WALWaitTestSuite))
}

func (s *WALWaitTestSuite) TestReadOnlySnapshotAheadOfWAL() {
	dir := s.T().TempDir()
	db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}, TestAppChainID)
	s.Require().NoError(err)
	for range 3 {
		s.Require().NoError(db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
		_, err = db.Commit()
		s.Require().NoError(err)
	}
	s.Require().NoError(db.WaitAsyncCommit())
	s.Require().NoError(db.RewriteSnapshot())
	// as after losing the unsynced wal tail in a crash.
	s.Require().NoError(db.walWriter.TruncateBack(2))
	s.Require().NoError(db.Close())

	ro, err := Load(dir, Options{ReadOnly: true}, TestAppChainID)
	s.Require().NoError(err)
	defer ro.Close()
	s.Require().Equal(int64(3), ro.SnapshotVersion())

	done := make(chan error, 1)
	var visited []int64
	go func() {
		done <- ro.TreeByName(testStoreName).TraverseStateChanges(1, 0, func(v int64, _ *ChangeSet) error {
			visited = append(visited, v)
			return nil
		})
	}()
	select {
	case err := <-done:
		s.Require().NoError(err)
		s.Require().Equal([]int64{1, 2}, visited)
	case <-time.After(walCatchupTimeout / 2):
		s.T().Fatal("read-only reader waited on a wal that can't advance")
	}
}

func (s *WALWaitTestSuite) TestWait() {
	const testTimeout = 200 * time.Millisecond

	commit := func(db *DB) error {
		if err := db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v2")); err != nil {
			return err
		}
		_, err := db.Commit()
		return err
	}
	// leaves commit info ahead of the wal until writer writes.
	commitThrough := func(t *testing.T, db *DB, writer writeAheadLog) error {
		t.Helper()
		db.walWriter = writer
		return commit(db)
	}
	killWriter := func(t *testing.T, db *DB) {
		t.Helper()
		// async: Commit may or may not see the death yet; sync: it must.
		err := commitThrough(t, db, failingWriteWAL{db.walWriter})
		if db.walChanSize < 0 {
			require.ErrorContains(t, err, simulatedWALWriteErr)
		}
	}
	// the async writer holds the commit's write until shortly after the wait starts.
	commitGated := func(t *testing.T, db *DB, writer writeAheadLog) {
		t.Helper()
		release := make(chan struct{})
		time.AfterFunc(testTimeout/4, func() { close(release) })
		require.NoError(t, commitThrough(t, db, gatedWriteWAL{writer, release}))
	}
	killWriterMidWait := func(t *testing.T, db *DB) {
		t.Helper()
		commitGated(t, db, failingWriteWAL{db.walWriter})
	}
	latchErr := func(_ *testing.T, db *DB) { db.latchWalErr(errors.New(simulatedLatchedErr)) }
	requireWriterErrLatched := func(t *testing.T, db *DB, healthyWriter writeAheadLog) {
		t.Helper()
		// safe once the writer has latched; only the latched error then carries the simulated failure.
		db.walWriter = healthyWriter
		version := db.Version()
		err := commit(db)
		require.ErrorContains(t, err, simulatedWALWriteErr)
		require.Equal(t, version, db.Version(), "a latched error must fail Commit before it saves a version")
		if db.walChanSize < 0 {
			require.ErrorIs(t, err, errSyncWALWrite)
		} else {
			require.ErrorIs(t, err, errAsyncWriterQuit)
		}
		require.ErrorContains(t, db.WaitAsyncCommit(), simulatedWALWriteErr)
		require.ErrorContains(t, db.Close(), simulatedWALWriteErr)
	}
	// a nil want skips the visited check.
	traverseExpect := func(start, end int64, want []int64) func(db *DB) error {
		return func(db *DB) error {
			var visited []int64
			if err := db.TreeByName(testStoreName).TraverseStateChanges(start, end, func(v int64, _ *ChangeSet) error {
				visited = append(visited, v)
				return nil
			}); err != nil {
				return err
			}
			if want != nil && !slices.Equal(visited, want) {
				return fmt.Errorf("visited versions %v, want %v", visited, want)
			}
			return nil
		}
	}
	traverse := traverseExpect(1, 0, nil)
	firstStoreVersions := func(db *DB) error {
		_, err := db.FirstStoreVersions([]string{testStoreName})
		return err
	}
	commitPathWait := func(target func(db *DB) int64, timeout time.Duration) func(db *DB) error {
		return func(db *DB) error {
			db.catchupTimeout = timeout
			return lockAndWaitCommittedVersion(db, target(db))
		}
	}
	committed := func(db *DB) int64 { return db.lastCommitInfo.Version }

	// mid-wait cases use the full timeout, past the test's cap, so the in-loop check must end them.
	testCases := []struct {
		name              string
		asyncCommitBuffer int
		initialVersion    uint32
		malleate          func(t *testing.T, db *DB)
		wait              func(db *DB) error
		expErr            string
		postCheck         func(t *testing.T, db *DB, healthyWriter writeAheadLog)
	}{
		{
			name: "wal catching up mid-wait is read in full",
			malleate: func(t *testing.T, db *DB) {
				t.Helper()
				commitGated(t, db, db.walWriter)
			},
			wait: func(db *DB) error {
				var last int64
				traversed := make(chan error, 1)
				go func() {
					traversed <- db.TreeByName(testStoreName).TraverseStateChanges(1, 0, func(v int64, _ *ChangeSet) error {
						last = v
						return nil
					})
				}()
				// the reader is now waiting and must not hold db.mtx; retried past brief locked sections.
				time.Sleep(testTimeout / 8)
				locked := false
				for range 5 {
					if locked = db.mtx.TryLock(); locked {
						db.mtx.Unlock()
						break
					}
					time.Sleep(time.Millisecond)
				}
				if !locked {
					return errors.New("reader holds db.mtx while waiting for the wal")
				}
				if err := <-traversed; err != nil {
					return err
				}
				if last != db.lastCommitInfo.Version {
					return fmt.Errorf("traversal stopped at version %d, want %d", last, db.lastCommitInfo.Version)
				}
				return nil
			},
		},
		{
			name: "reader times out when commit info is ahead of a healthy wal",
			malleate: func(_ *testing.T, db *DB) {
				db.catchupTimeout = testTimeout
				db.lastCommitInfo.Version++
			},
			wait:   traverse,
			expErr: walTimeoutErr,
		},
		{
			name: "FirstStoreVersions times out when commit info is ahead of a healthy wal",
			malleate: func(_ *testing.T, db *DB) {
				db.catchupTimeout = testTimeout
				db.lastCommitInfo.Version++
			},
			wait:   firstStoreVersions,
			expErr: walTimeoutErr,
		},
		{
			// reaching the target takes twice the timeout, but each step is within it.
			name:     "a slow but advancing wal doesn't time out",
			malleate: func(_ *testing.T, db *DB) { db.catchupTimeout = testTimeout },
			wait: func(db *DB) error {
				log := advancingWAL{db.walReader, time.Now(), testTimeout / 2}
				return db.waitForWAL(walTarget{log: log, initialVersion: db.initialVersion, version: 5}, walReadPollInterval)
			},
		},
		{
			name:     "FirstStoreVersions with no stores reports a latched wal error",
			malleate: latchErr,
			wait: func(db *DB) error {
				m, err := db.FirstStoreVersions(nil)
				if err != nil && m != nil {
					return errors.New("got a result map along with the error")
				}
				return err
			},
			expErr: simulatedLatchedErr,
		},
		{
			name:     "reader of a range already in the wal doesn't wait for later commits",
			malleate: func(_ *testing.T, db *DB) { db.lastCommitInfo.Version++ },
			wait:     traverseExpect(1, 1, []int64{1}),
		},
		{
			name:           "range below initialVersion is empty",
			initialVersion: 100,
			wait:           traverseExpect(1, 5, []int64{}),
		},
		{
			// the default catch-up timeout exceeds the test's cap, so only the guard returns in time.
			name: "target below initialVersion on an empty wal doesn't wait",
			wait: func(db *DB) error {
				return db.waitForWAL(walTarget{log: emptyWAL{db.walReader}, initialVersion: 100, version: 5}, walReadPollInterval)
			},
		},
		{
			// end is past the wal too, so only the reversed-range check avoids the full timeout.
			name:     "reversed range is empty without waiting",
			malleate: func(_ *testing.T, db *DB) { db.lastCommitInfo.Version += 3 },
			wait:     traverseExpect(4, 3, []int64{}),
		},
		{
			name: "reversed range inside the wal is empty",
			malleate: func(t *testing.T, db *DB) {
				t.Helper()
				for range 2 {
					require.NoError(t, commit(db))
				}
				require.NoError(t, db.WaitAsyncCommit())
			},
			wait: traverseExpect(3, 1, []int64{}),
		},
		{
			name:     "reversed range reports a latched wal error",
			malleate: latchErr,
			wait:     traverseExpect(4, 3, []int64{}),
			expErr:   simulatedLatchedErr,
		},
		{
			name:     "latched writer error fails a reader even when the wal is caught up",
			malleate: latchErr,
			wait:     traverse,
			expErr:   simulatedLatchedErr,
		},
		{
			name:      "async writer dying mid-wait fails a reader",
			malleate:  killWriterMidWait,
			wait:      traverse,
			expErr:    simulatedWALWriteErr,
			postCheck: requireWriterErrLatched,
		},
		{
			// as right after a reload: the snapshot is ahead of the wal, which is still catching up.
			name: "a snapshot ahead of the wal doesn't end the wait",
			malleate: func(t *testing.T, db *DB) {
				t.Helper()
				commitGated(t, db, db.walWriter)
				require.NoError(t, db.RewriteSnapshot())
				require.NoError(t, db.Reload())
				require.Equal(t, db.lastCommitInfo.Version, db.SnapshotVersion())
			},
			wait: traverseExpect(1, 0, []int64{1, 2}),
		},
		{
			// unbuffered: the next commit blocks on the send to the busy writer, then sees it quit.
			name:      "async writer dying during a commit's send fails that commit",
			malleate:  killWriterMidWait,
			wait:      commit,
			expErr:    simulatedWALWriteErr,
			postCheck: requireWriterErrLatched,
		},
		{
			name:              "buffered async writer death fails a later commit",
			asyncCommitBuffer: 16,
			malleate:          killWriter,
			wait: func(db *DB) error {
				for range 20 {
					if err := commit(db); err != nil {
						return err
					}
					time.Sleep(5 * time.Millisecond)
				}
				return errors.New("async wal writer death never failed a commit")
			},
			expErr:    simulatedWALWriteErr,
			postCheck: requireWriterErrLatched,
		},
		{
			name:     "async writer dying mid-wait fails the commit-path wait",
			malleate: killWriterMidWait,
			wait:     commitPathWait(committed, walCatchupTimeout),
			expErr:   simulatedWALWriteErr,
		},
		{
			name: "latched writer error aborts the snapshot rewrite catch-up",
			malleate: func(t *testing.T, db *DB) {
				t.Helper()
				db.lastCommitInfo.Version++
				latchErr(t, db)
				injectSnapshotRewriteResult(db, db.MultiTree.Copy(0))
			},
			wait: func(db *DB) error {
				db.mtx.Lock()
				defer db.mtx.Unlock()
				return db.checkBackgroundSnapshotRewrite()
			},
			expErr: simulatedLatchedErr,
		},
		{
			name:     "latched writer error fails a wait that needs no wal",
			malleate: latchErr,
			wait:     commitPathWait(func(*DB) int64 { return 0 }, testTimeout),
			expErr:   simulatedLatchedErr,
		},
		{
			name: "commit-path wait succeeds when caught up",
			wait: commitPathWait(committed, testTimeout),
		},
		{
			// a concurrent commit can move the wal past the target between polls.
			name: "commit-path wait succeeds when the wal is past the target",
			malleate: func(t *testing.T, db *DB) {
				t.Helper()
				require.NoError(t, commitThrough(t, db, db.walWriter))
				require.NoError(t, db.WaitAsyncCommit())
			},
			wait: commitPathWait(func(db *DB) int64 { return db.lastCommitInfo.Version - 1 }, testTimeout),
		},
		{
			name:   "commit-path wait times out on a wal that never catches up",
			wait:   commitPathWait(func(db *DB) int64 { return db.lastCommitInfo.Version + 1000 }, testTimeout),
			expErr: walTimeoutErr,
		},
		{
			name:      "dead async writer fails FirstStoreVersions",
			malleate:  killWriter,
			wait:      firstStoreVersions,
			expErr:    simulatedWALWriteErr,
			postCheck: requireWriterErrLatched,
		},
		{
			name:              "failed sync wal write fails TraverseStateChanges",
			asyncCommitBuffer: -1,
			malleate:          killWriter,
			wait:              traverse,
			expErr:            simulatedWALWriteErr,
			postCheck:         requireWriterErrLatched,
		},
		{
			name:              "failed sync wal write fails FirstStoreVersions",
			asyncCommitBuffer: -1,
			malleate:          killWriter,
			wait:              firstStoreVersions,
			expErr:            simulatedWALWriteErr,
			postCheck:         requireWriterErrLatched,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			t := s.T()
			db, err := Load(t.TempDir(), Options{
				CreateIfMissing:   true,
				InitialStores:     []string{testStoreName},
				AsyncCommitBuffer: tc.asyncCommitBuffer,
				InitialVersion:    tc.initialVersion,
			}, TestAppChainID)
			require.NoError(t, err)
			healthyWriter := db.walWriter
			// a hung wait can still hold db.mtx, so Close only once the wait returned.
			waited := false
			defer func() {
				if waited {
					_ = db.Close()
				}
			}()

			require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
			_, err = db.Commit()
			require.NoError(t, err)
			require.NoError(t, db.WaitAsyncCommit())
			if tc.malleate != nil {
				tc.malleate(t, db)
			}
			done := make(chan error, 1)
			go func() { done <- tc.wait(db) }()
			select {
			case err := <-done:
				waited = true
				if tc.expErr == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.expErr)
				}
			case <-time.After(testTimeout * 10):
				t.Fatal("wal wait spun forever")
			}
			if tc.postCheck != nil {
				tc.postCheck(t, db, healthyWriter)
			}
		})
	}
}

func TestCopyWithCacheSizeCarriesEarliestVersion(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
		CacheSize:       16,
	}, TestAppChainID)
	require.NoError(t, err)
	defer db.Close()

	require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, "k", "v")))
	_, err = db.Commit()
	require.NoError(t, err)

	cp := db.CopyWithCacheSize(0)
	defer cp.Close()
	require.Same(t, db.earliestSnapshotCache, cp.earliestSnapshotCache)
	// the cache is shared, so the copy's first scan fills it for the live db too.
	_, err = cp.EarliestVersion()
	require.NoError(t, err)
	require.EqualValues(t, earliestIsGenesis, db.earliestSnapshotCache.Load())
	require.Nil(t, cp.TreeByName(testStoreName).cache)
	require.NotNil(t, db.TreeByName(testStoreName).cache)
	require.Equal(t, []byte("v"), cp.TreeByName(testStoreName).Get([]byte("k")))
}

func TestEarliestVersionCopyTakenBeforeSetInitialVersion(t *testing.T) {
	db, err := Load(t.TempDir(), Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	stale := db.CopyWithCacheSize(0)
	defer func() { require.NoError(t, stale.Close()) }()
	require.NoError(t, db.SetInitialVersion(100))

	// the stale copy fills the shared cache first; its own fallback must not reach newer readers.
	got, err := stale.EarliestVersion()
	require.NoError(t, err)
	require.EqualValues(t, 1, got)

	fresh := db.CopyWithCacheSize(0)
	defer func() { require.NoError(t, fresh.Close()) }()
	for _, reader := range []*DB{db, fresh} {
		got, err = reader.EarliestVersion()
		require.NoError(t, err)
		require.EqualValues(t, 100, got)
	}
}

func TestReadOnlyOpenLeavesTornWALTail(t *testing.T) {
	dir := t.TempDir()
	db, err := Load(dir, Options{
		CreateIfMissing: true,
		InitialStores:   []string{testStoreName},
	}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	for i := 0; i < 3; i++ {
		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, fmt.Sprintf("k%d", i), "v")))
		_, err := db.Commit()
		require.NoError(t, err)
	}
	require.NoError(t, lockAndWaitCommittedVersion(db, 3))

	// a half-written entry, as seen while the writer is mid-append.
	tail := filepath.Join(walPath(dir), "00000000000000000001")
	f, err := os.OpenFile(tail, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Write([]byte{0x80, 0x01, 0x00})
	require.NoError(t, err)
	require.NoError(t, f.Close())
	before, err := os.ReadFile(tail)
	require.NoError(t, err)

	testCases := []struct {
		name string
		open func() (int64, error)
	}{
		{
			name: "Load",
			open: func() (int64, error) {
				ro, err := Load(dir, Options{ReadOnly: true}, TestAppChainID)
				if err != nil {
					return 0, err
				}
				return ro.Version(), ro.Close()
			},
		},
		{
			name: "GetLatestVersion",
			open: func() (int64, error) { return GetLatestVersion(dir) },
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			version, err := tc.open()
			require.NoError(t, err)
			require.EqualValues(t, 3, version)

			after, err := os.ReadFile(tail)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestLoadReleasesResourcesOnFailure(t *testing.T) {
	// a pending TruncateFront and TruncateBack at once is corrupt.
	corruptWALDir := func(t *testing.T, dir string) {
		t.Helper()
		for _, name := range []string{"00000000000000000002.START", "00000000000000000002.END"} {
			require.NoError(t, os.WriteFile(filepath.Join(walPath(dir), name), nil, 0o600))
		}
	}

	testCases := []struct {
		name string
		// skip building a committed db first; malleate then gets a nil db.
		emptyDir bool
		// root ignores directory permissions, which these cases rely on.
		needsNonRoot bool
		malleate     func(t *testing.T, dir string, db *DB) Options
		expErr       string
	}{
		{
			name:         "tmp dir cleanup fails",
			needsNonRoot: true,
			malleate: func(t *testing.T, dir string, _ *DB) Options {
				t.Helper()
				locked := filepath.Join(dir, "snapshot-9"+TmpSuffix, "locked")
				require.NoError(t, os.MkdirAll(locked, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(locked, "f"), nil, 0o600))
				require.NoError(t, os.Chmod(locked, 0o500))
				t.Cleanup(func() { require.NoError(t, os.Chmod(locked, 0o700)) })
				return Options{}
			},
			expErr: "fail to cleanup tmp directories",
		},
		{
			name: "target snapshot pruned",
			malleate: func(t *testing.T, dir string, _ *DB) Options {
				t.Helper()
				require.NoError(t, os.RemoveAll(filepath.Join(dir, snapshotName(0))))
				return Options{TargetVersion: 1}
			},
			expErr: "target version is pruned",
		},
		{
			name: "snapshot load fails",
			malleate: func(t *testing.T, dir string, _ *DB) Options {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(currentPath(dir), MetadataFileName)))
				return Options{}
			},
			expErr: MetadataFileName + ": no such file or directory",
		},
		{
			name: "wal open fails",
			malleate: func(t *testing.T, dir string, _ *DB) Options {
				t.Helper()
				corruptWALDir(t, dir)
				return Options{}
			},
			expErr: "corrupt",
		},
		{
			name: "read-only wal open fails",
			malleate: func(t *testing.T, dir string, _ *DB) Options {
				t.Helper()
				corruptWALDir(t, dir)
				return Options{ReadOnly: true}
			},
			expErr: "corrupt",
		},
		{
			name: "wal replay fails",
			malleate: func(t *testing.T, _ string, db *DB) Options {
				t.Helper()
				return Options{TargetVersion: uint32(corruptTrailingWALEntry(t, db))}
			},
			expErr: "unmarshal wal log failed",
		},
		{
			name: "read-only wal replay fails",
			malleate: func(t *testing.T, _ string, db *DB) Options {
				t.Helper()
				return Options{ReadOnly: true, TargetVersion: uint32(corruptTrailingWALEntry(t, db))}
			},
			expErr: "unmarshal wal log failed",
		},
		{
			name: "rollback fails",
			malleate: func(t *testing.T, dir string, _ *DB) Options {
				t.Helper()
				// a regular file where the current symlink belongs fails Readlink.
				require.NoError(t, os.Remove(currentPath(dir)))
				require.NoError(t, os.WriteFile(currentPath(dir), nil, 0o600))
				return Options{TargetVersion: 3, LoadForOverwriting: true}
			},
			expErr: "fail to read current version",
		},
		{
			name:         "rollback wal truncation fails",
			needsNonRoot: true,
			malleate: func(t *testing.T, dir string, _ *DB) Options {
				t.Helper()
				// a read-only wal dir fails TruncateBack.
				require.NoError(t, os.Chmod(walPath(dir), 0o500))
				t.Cleanup(func() { require.NoError(t, os.Chmod(walPath(dir), 0o700)) })
				return Options{TargetVersion: 2, LoadForOverwriting: true}
			},
			expErr: "fail to truncate wal logs",
		},
		{
			// the DB already owns its resources here, so Load must close it once, not twice.
			name:     "initial upgrade fails",
			emptyDir: true,
			malleate: func(*testing.T, string, *DB) Options {
				return Options{CreateIfMissing: true, InitialStores: []string{testStoreName, testStoreName}}
			},
			expErr: "memiavl tree name conflicts",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needsNonRoot && os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions")
			}
			dir := t.TempDir()
			var opts Options
			if tc.emptyDir {
				opts = tc.malleate(t, dir, nil)
			} else {
				db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}}, TestAppChainID)
				require.NoError(t, err)
				for i := 0; i < 3; i++ {
					require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, fmt.Sprintf("k%d", i), "v")))
					_, err := db.Commit()
					require.NoError(t, err)
				}
				// the genesis snapshot is empty and maps no files.
				require.NoError(t, db.RewriteSnapshot())
				require.NoError(t, db.Reload())
				require.NoError(t, db.WaitAsyncCommit())
				opts = tc.malleate(t, dir, db)
				require.NoError(t, db.Close())
			}

			// a GC-run finalizer could close a leaked fd and hide the leak.
			defer debug.SetGCPercent(debug.SetGCPercent(-1))
			before := countOpenFDsUnder(t, dir)

			_, err := Load(dir, opts, TestAppChainID)
			require.ErrorContains(t, err, tc.expErr)
			// a repeated cleanup would join these WAL and lock close errors into the returned
			// one; closing the tree twice is a harmless no-op.
			for _, closed := range []error{wal.ErrClosed, os.ErrClosed, syscall.EBADF} {
				require.NotErrorIs(t, err, closed, "cleanup must release everything exactly once")
			}
			require.Equal(t, before, countOpenFDsUnder(t, dir), "the loaded snapshot, wal and lock files must be closed")

			// read-only loads never take the lock, so this only checks the writable cases.
			lock, err := LockFile(filepath.Join(dir, LockFileName))
			require.NoError(t, err, "a failed Load must release the db lock")
			require.NoError(t, errors.Join(lock.Unlock(), lock.Destroy()))
		})
	}
}

func TestRollback(t *testing.T) {
	testCases := []struct {
		name           string
		needsNonRoot   bool
		initialVersion uint32
		target         uint32
		// may return a repair, which must be idempotent.
		malleate     func(t *testing.T, dir string) (repair func())
		expErr       string
		expErrIs     error
		expCurrent   int64
		expSnapshots []int64
		retryable    bool
	}{
		{
			name:   "target is the last wal entry",
			target: 5,
		},
		{
			name:   "target is a snapshot height",
			target: 4,
		},
		{
			name:   "target is the first wal entry",
			target: 3,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				truncateWALFront(t, dir, 3)
				return nil
			},
		},
		{
			name:           "initial version above 1",
			initialVersion: 10,
			target:         12,
		},
		{
			name:   "a crash left the tmp current link behind",
			target: 3,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				require.NoError(t, os.Symlink(snapshotName(2), currentTmpPath(dir)))
				return nil
			},
		},
		{
			name:   "newer snapshot deletion fails",
			target: 3,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				return blockSnapshotRemoval(t, dir, 4)
			},
			expErr:       "fail to prune snapshots: version 4",
			expCurrent:   2,
			expSnapshots: []int64{0, 2, 4},
			retryable:    true,
		},
		{
			// snapshot 4, the old current, goes first, so the link must already have moved.
			name:   "deletion fails after the old current snapshot is gone",
			target: 1,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				return blockSnapshotRemoval(t, dir, 2)
			},
			expErr:       "fail to prune snapshots: version 2",
			expCurrent:   0,
			expSnapshots: []int64{0, 2},
			retryable:    true,
		},
		{
			name:         "wal truncation fails",
			needsNonRoot: true,
			target:       3,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				// a read-only wal dir fails TruncateBack.
				require.NoError(t, os.Chmod(walPath(dir), 0o500))
				return func() { require.NoError(t, os.Chmod(walPath(dir), 0o700)) }
			},
			expErr:       "fail to truncate wal logs",
			expCurrent:   2,
			expSnapshots: []int64{0, 2},
			retryable:    true,
		},
		{
			// a snapshot-height target needs no replay, so only the first-index bound rejects it.
			name:   "target below the wal",
			target: 2,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				truncateWALFront(t, dir, 3)
				return nil
			},
			expErr:       "target version 2 is outside the wal",
			expErrIs:     wal.ErrOutOfRange,
			expCurrent:   4,
			expSnapshots: []int64{0, 2, 4},
		},
		{
			// catchupWAL would fail first if the check ran after it.
			name:   "target below the wal needs a replay",
			target: 3,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				truncateWALFront(t, dir, 4)
				return nil
			},
			expErr:       "target version 3 is outside the wal",
			expErrIs:     wal.ErrOutOfRange,
			expCurrent:   4,
			expSnapshots: []int64{0, 2, 4},
		},
		{
			name:   "target above the wal",
			target: 6,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				// an older current makes a link move observable.
				require.NoError(t, updateCurrentSymlink(dir, snapshotName(2)))
				return nil
			},
			expErr:       "target version 6 is outside the wal",
			expErrIs:     wal.ErrOutOfRange,
			expCurrent:   2,
			expSnapshots: []int64{0, 2, 4},
		},
		{
			// an empty WAL reports index 0 as both its first and last index.
			name:           "empty wal, target just below the initial version",
			initialVersion: 10,
			target:         9,
			malleate: func(t *testing.T, dir string) func() {
				t.Helper()
				require.NoError(t, os.RemoveAll(walPath(dir)))
				return nil
			},
			expErr:       "target version 9 is outside the wal",
			expErrIs:     wal.ErrOutOfRange,
			expCurrent:   13,
			expSnapshots: []int64{0, 11, 13},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needsNonRoot && os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions")
			}
			dir := newRollbackTestDB(t, tc.initialVersion)
			repair := func() {}
			if tc.malleate != nil {
				if r := tc.malleate(t, dir); r != nil {
					repair = r
				}
			}
			t.Cleanup(repair)
			latest, err := GetLatestVersion(dir)
			require.NoError(t, err)
			rollback := Options{TargetVersion: tc.target, LoadForOverwriting: true}

			if tc.expErr != "" {
				_, err := Load(dir, rollback, TestAppChainID)
				require.ErrorContains(t, err, tc.expErr)
				if tc.expErrIs != nil {
					require.ErrorIs(t, err, tc.expErrIs)
				}
				repair()

				current, err := os.Readlink(currentPath(dir))
				require.NoError(t, err)
				require.Equal(t, snapshotName(tc.expCurrent), current)
				var snapshots []int64
				require.NoError(t, traverseSnapshots(dir, true, func(v int64) (bool, error) {
					snapshots = append(snapshots, v)
					return false, nil
				}))
				require.Equal(t, tc.expSnapshots, snapshots)
				requireChainEndsAt(t, dir, latest)

				if !tc.retryable {
					return
				}
			}

			db, err := Load(dir, rollback, TestAppChainID)
			require.NoError(t, err)
			require.EqualValues(t, tc.target, db.Version())
			require.NoError(t, db.Close())
			requireChainEndsAt(t, dir, int64(tc.target))
			for v := int64(tc.target) + 1; v <= latest; v++ {
				require.NoDirExists(t, filepath.Join(dir, snapshotName(v)))
			}
		})
	}
}

// commits 5 heights from the initial version, writing key k<version> at each, with snapshots at
// the 2nd and 4th: snapshots 0, 2 and 4 by default, or 0, 11 and 13 from initial version 10.
func newRollbackTestDB(t *testing.T, initialVersion uint32) string {
	t.Helper()
	dir := t.TempDir()
	db, err := Load(dir, Options{CreateIfMissing: true, InitialStores: []string{testStoreName}, InitialVersion: initialVersion}, TestAppChainID)
	require.NoError(t, err)
	first := max(int64(initialVersion), 1)
	for v := first; v < first+5; v++ {
		require.NoError(t, db.ApplyChangeSets(mockNameChangeSet(testStoreName, fmt.Sprintf("k%d", v), "v")))
		committed, err := db.Commit()
		require.NoError(t, err)
		require.Equal(t, v, committed)
		if v == first+1 || v == first+3 {
			require.NoError(t, db.RewriteSnapshot())
		}
	}
	require.NoError(t, db.Close())
	return dir
}

func requireChainEndsAt(t *testing.T, dir string, version int64) {
	t.Helper()
	db, err := Load(dir, Options{}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	require.Equal(t, version, db.Version())
	require.NotNil(t, db.TreeByName(testStoreName).Get([]byte(fmt.Sprintf("k%d", version))))
	require.Nil(t, db.TreeByName(testStoreName).Get([]byte(fmt.Sprintf("k%d", version+1))))
}

func truncateWALFront(t *testing.T, dir string, index uint64) {
	t.Helper()
	wl, err := OpenWAL(walPath(dir), &wal.Options{NoCopy: true, NoSync: true})
	require.NoError(t, err)
	require.NoError(t, errors.Join(wl.TruncateFront(index), wl.Close()))
}

// a file at the rename target makes the snapshot deletion fail; returns an idempotent repair.
func blockSnapshotRemoval(t *testing.T, dir string, version int64) func() {
	t.Helper()
	blocker := filepath.Join(dir, snapshotName(version)+TmpSuffix)
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	return func() { require.NoError(t, os.RemoveAll(blocker)) }
}

func TestReadOnlyLoadDoesNotCorruptLiveWAL(t *testing.T) {
	dir := t.TempDir()
	logger := &recordingLogger{}
	db, err := Load(dir, Options{
		Logger:             logger,
		CreateIfMissing:    true,
		InitialStores:      []string{testStoreName},
		SnapshotInterval:   2,
		SnapshotKeepRecent: 2,
	}, TestAppChainID)
	require.NoError(t, err)
	writerClosed := false
	t.Cleanup(func() {
		if !writerClosed {
			_ = db.Close()
		}
	})

	var (
		wg         sync.WaitGroup
		done       = make(chan struct{})
		latest     atomic.Int64
		hashes     sync.Map // version -> root hash
		loads      atomic.Int64
		loaded     atomic.Int64
		loadErrs   sync.Map
		mismatches sync.Map
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				v := latest.Load()
				if v == 0 {
					continue
				}
				// mirrors rootmulti loadAtVersion
				ro, err := Load(dir, Options{ReadOnly: true, TargetVersion: uint32(v)}, TestAppChainID)
				loads.Add(1)
				if err != nil {
					loadErrs.Store(err.Error(), struct{}{})
					continue
				}
				want, _ := hashes.Load(v)
				if got := ro.TreeByName(testStoreName).RootHash(); ro.Version() != v || !bytes.Equal(want.([]byte), got) {
					mismatches.Store(fmt.Sprintf("Load(%d): version %d, hash %X, want %X", v, ro.Version(), got, want), struct{}{})
				}
				loaded.Add(1)
				_ = ro.Close()
				if latestVersion, err := GetLatestVersion(dir); err != nil {
					loadErrs.Store(err.Error(), struct{}{})
				} else if latestVersion < v {
					mismatches.Store(fmt.Sprintf("GetLatestVersion: %d, want >= %d", latestVersion, v), struct{}{})
				}
			}
		}()
	}
	stopReaders := sync.OnceFunc(func() {
		close(done)
		wg.Wait()
	})
	t.Cleanup(stopReaders)

	const versions = 300
	for v := 1; v <= versions; v++ {
		// Large entries widen the window where a reader sees a half-written tail
		// entry, and roll WAL segments so pruning exercises TruncateFront.
		value := make([]byte, 256*1024)
		value[0] = byte(v)
		require.NoError(t, db.ApplyChangeSets([]*NamedChangeSet{
			{Name: testStoreName, Changeset: ChangeSet{Pairs: []*KVPair{{Key: []byte("k"), Value: value}}}},
		}))
		_, err := db.Commit()
		require.NoError(t, err, "commit version %d", v)
		require.NoError(t, lockAndWaitCommittedVersion(db, int64(v)))
		hashes.Store(int64(v), db.TreeByName(testStoreName).RootHash())
		latest.Store(int64(v))
	}
	stopReaders()

	t.Logf("read-only loads: %d, succeeded: %d", loads.Load(), loaded.Load())
	// a load can still fail if pruning removes its snapshot mid-load; it must never return wrong state.
	loadErrs.Range(func(k, _ any) bool {
		t.Log("read-only load error:", k)
		return true
	})
	var wrong []string
	mismatches.Range(func(k, _ any) bool {
		wrong = append(wrong, k.(string))
		return true
	})
	require.Empty(t, wrong)
	require.Positive(t, loaded.Load())

	lastHash := db.TreeByName(testStoreName).RootHash()
	writerClosed = true
	require.NoError(t, db.Close())
	require.NotContains(t, logger.Errors(), "failed to truncate wal")

	reopened, err := Load(dir, Options{}, TestAppChainID)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	require.EqualValues(t, versions, reopened.Version())
	require.Equal(t, lastHash, reopened.TreeByName(testStoreName).RootHash())
}
