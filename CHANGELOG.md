# Changelog

## UNRELEASED

- [#107](https://github.com/crypto-org-chain/cronos-store/pull/107) fix(versiondb): make verify fail on worker panics, dedup stores and keep loaded stores (behavior change: loaded stores without change sets now count in the app hash)
- [#170](https://github.com/crypto-org-chain/cronos-store/pull/170) fix(versiondb): fix changeset dump flags and read dump-versiondb history in windows (CLI breaking: `to-versiondb` requires `--store`, and invalid versions, zlib levels, store lists and store names are errors)
- [#164](https://github.com/crypto-org-chain/cronos-store/pull/164) perf(store): reuse cached historical DBs in CacheMultiStoreWithVersion
- [#171](https://github.com/crypto-org-chain/cronos-store/pull/171) fix(versiondb): free RocksDB options leaked by NewVersionDBOpts and NewStore (API breaking: `AppRocksDBOptions` must return new options on each call)
- [#166](https://github.com/crypto-org-chain/cronos-store/pull/166) perf(versiondb): cut allocations and cgo calls on tsrocksdb reads and writes
- [#163](https://github.com/crypto-org-chain/cronos-store/pull/163) perf(versiondb): use a native timestamp comparator
- [#165](https://github.com/crypto-org-chain/cronos-store/pull/165) build(deps): bump grocksdb to v1.11.1 and RocksDB to v11.1.2 (requires RocksDB >= 11.1)
- [#168](https://github.com/crypto-org-chain/cronos-store/pull/168) perf(memiavl): walk persisted leaves by index in the iterator
- [#167](https://github.com/crypto-org-chain/cronos-store/pull/167) perf(memiavl): keep the MemNode hash inline and hash without allocations
- [#106](https://github.com/crypto-org-chain/cronos-store/pull/106) fix(memiavl): reject metadata with no commit info and cache a snapshot-0 marker instead of the initial-version fallback (a writable Load recreates snapshot-0 if its metadata was torn before any commit)
- [#102](https://github.com/crypto-org-chain/cronos-store/pull/102) fix(store): serve latest-height reads from a copy-on-write snapshot (API breaking: memiavl copies must be closed, and DB copies are read-only)
- [#159](https://github.com/crypto-org-chain/cronos-store/pull/159) fix(store): tolerate missing memiavl trees in store upgrades
- [#158](https://github.com/crypto-org-chain/cronos-store/pull/158) fix(memiavlstore): return an error instead of panicking when a query proof can't be built
- [#154](https://github.com/crypto-org-chain/cronos-store/pull/154) feat: upgrade to cosmos-sdk v0.55 (fork release/v0.55.x)
- [#155](https://github.com/crypto-org-chain/cronos-store/pull/155) ci: build rocksdb with FAIL_ON_WARNINGS=OFF
- [#150](https://github.com/crypto-org-chain/cronos-store/pull/150) fix(memiavl): bound WAL catch-up waits and latch sync WAL write errors
- [#138](https://github.com/crypto-org-chain/cronos-store/pull/138) feat(versiondb): add compact-versiondb command with rate limit
- [#144](https://github.com/crypto-org-chain/cronos-store/pull/144) fix(memiavl): delete newer snapshots before cutting back the WAL on rollback
- [#140](https://github.com/crypto-org-chain/cronos-store/pull/140) fix(memiavl): release the lock, tree and WAL when Load fails
- [#141](https://github.com/crypto-org-chain/cronos-store/pull/141) fix(memiavl): stop leaking a pond worker-pool goroutine on every Load
- [#132](https://github.com/crypto-org-chain/cronos-store/pull/132) fix(memiavl): keep read-only Load from modifying the live WAL
- [#137](https://github.com/crypto-org-chain/cronos-store/pull/137) fix(versiondb): compress flushed sst files
- [#130](https://github.com/crypto-org-chain/cronos-store/pull/130) fix(memiavl): close opened trees on LoadMultiTree failure and lock file on LockFile failure
- [#129](https://github.com/crypto-org-chain/cronos-store/pull/129) fix(memiavl): close loaded MultiTree when Close drains a finished snapshot rewrite
- [#135](https://github.com/crypto-org-chain/cronos-store/pull/135) fix(memiavl): fail the snapshot rewrite when a tree write panics

## v1.9.0

- [#83](https://github.com/crypto-org-chain/cronos-store/pull/83) fix(memiavl): avoid walIndex underflow when pruning with initialVersion>1
- [#80](https://github.com/crypto-org-chain/cronos-store/pull/80) fix(memiavl): bound the WAL catch-up wait instead of spinning forever
- [#110](https://github.com/crypto-org-chain/cronos-store/pull/110) fix(store): disable zero-copy for historical queries so results outlive the DB cache
- [#85](https://github.com/crypto-org-chain/cronos-store/pull/85) fix(memiavl): preserve configured CacheSize across background snapshot rewrite
- [#86](https://github.com/crypto-org-chain/cronos-store/pull/86) fix(memiavl): close WAL after reading latest version in GetLatestVersion
- [#82](https://github.com/crypto-org-chain/cronos-store/pull/82) fix(memiavl): close loaded MultiTree when CatchupWAL fails during snapshot rewrite
- [#78](https://github.com/crypto-org-chain/cronos-store/pull/78) fix(store): return error for unknown store name in Query instead of panicking
- [#89](https://github.com/crypto-org-chain/cronos-store/pull/89) fix(versiondb): close store on all to-versiondb error paths
- [#87](https://github.com/crypto-org-chain/cronos-store/pull/87) fix(memiavl): fsync directory after snapshot rename and current-symlink swap
- [#88](https://github.com/crypto-org-chain/cronos-store/pull/88) fix(versiondb): strip store prefix from iterator Domain() bounds
- [#90](https://github.com/crypto-org-chain/cronos-store/pull/90) fix(versiondb): bump every store's tree version in verifyOneStore, not just changed ones
- [#91](https://github.com/crypto-org-chain/cronos-store/pull/91) fix(memiavl): reconcile lastCommitInfo against loaded trees on clean restart
- [#84](https://github.com/crypto-org-chain/cronos-store/pull/84) fix(memiavl): compare against original file size in truncateCorruptedTail
- [#81](https://github.com/crypto-org-chain/cronos-store/pull/81) fix(memiavl): return error instead of panicking on empty-tree membership proof
- [#75](https://github.com/crypto-org-chain/cronos-store/pull/75) fix(memiavl): abort `Commit` on an async WAL write error instead of deadlocking on the `walChan` send under `db.mtx`; also break the snapshot catch-up loop and free the completed snapshot tree when the writer dies.
- [#76](https://github.com/crypto-org-chain/cronos-store/pull/76) fix(store): validate memiavl tree membership on load.

## v1.8.0

- [#73](https://github.com/crypto-org-chain/cronos-store/pull/73) fix(memiavl): treat `endVersion == 0` as "to latest" (consistently in `TraverseStateChanges` and `CatchupWAL`) and reject a negative `endVersion` with an error instead of silently traversing nothing.
- [#74](https://github.com/crypto-org-chain/cronos-store/pull/74) fix(memiavl): honor the early-stop return value in `ScanPostOrder` so the scan stops when the callback returns true, instead of always walking the whole tree.
- [#72](https://github.com/crypto-org-chain/cronos-store/pull/72) fix(versiondb): mark s/latest only after a clean snapshot read.
- [#71](https://github.com/crypto-org-chain/cronos-store/pull/71) fix(versiondb): free the value slice on GetAtVersionSlice's skipVersionZero early return to avoid a C-heap leak.
- [#70](https://github.com/crypto-org-chain/cronos-store/pull/70) fix(versiondb): use the passed version in buildCommitInfo.
- [#69](https://github.com/crypto-org-chain/cronos-store/pull/69) fix(memiavl): reject malformed branch node and avoid import hang.
- [#49](https://github.com/crypto-org-chain/cronos-store/pull/49) perf(memiavl): pool sha256 hashers in `HashNode` to reduce per-call allocations (~15% faster, −53% bytes/op).
- [#65](https://github.com/crypto-org-chain/cronos-store/pull/65) fix(store): guard against IAVL node before store item in state-sync restore.
- [#68](https://github.com/crypto-org-chain/cronos-store/pull/68) fix(deps): use crypto-org-chain/cosmos-sdk fork (release/v0.54.x, includes #1816) so historical-height queries close the read-only memiavl DB instead of leaking fds/mmaps.
- [#67](https://github.com/crypto-org-chain/cronos-store/pull/67) fix(memiavl): retain previous MultiTree generation across a reload to avoid a use-after-free of the mmap'd snapshot shared by copies.
- [#66](https://github.com/crypto-org-chain/cronos-store/pull/66) fix(memiavl): synchronize snapshot prune goroutine with Close.
- [#64](https://github.com/crypto-org-chain/cronos-store/pull/64) fix(versiondb): return real error when snapshot store name is empty.
- [#57](https://github.com/crypto-org-chain/cronos-store/pull/57) feat: upgrade to cosmos-sdk v0.54.3 (fork branch backport/26023-staking-queue-optimization).
- [#60](https://github.com/crypto-org-chain/cronos-store/pull/60) fix(versiondb): propagate readSnapshotEntries error in restore-versiondb.
- [#56](https://github.com/crypto-org-chain/cronos-store/pull/56) fix(versiondb): fix use-after-free in tsrocksdb iterator — ReadOptions must outlive the iterator to prevent dangling pointer in DBIter::timestamp_ub_.
- [#55](https://github.com/crypto-org-chain/cronos-store/pull/55) fix(versiondb): ignore non-leaf nodes data in restore-versiondb cli command.
- [#54](https://github.com/crypto-org-chain/cronos-store/pull/54) fix(store): close memiavl db loaded in CacheMultiStoreWithVersion.
- [#50](https://github.com/crypto-org-chain/cronos-store/pull/50) perf(store): add LRU cache for historical DB instances.
- [#47](https://github.com/crypto-org-chain/cronos-store/pull/47) feat(cosmos-sdk): Optimize staking end-block queue through using pending queue slots instead of iterators.
- [#45](https://github.com/crypto-org-chain/cronos-store/pull/45) feat: use rocksdb v10.9.1.
- [#41](https://github.com/crypto-org-chain/cronos-store/pull/41) fix: update cosmos-sdk with signature incarnation cache removed for SigVerificationDecorator
- [#40](https://github.com/crypto-org-chain/cronos-store/pull/40) fix: update cosmos-sdk with pre-estimate bug fixed
- [#34](https://github.com/crypto-org-chain/cronos-store/pull/34) feat: use rocksdb v10.6.2.
- [#38](https://github.com/crypto-org-chain/cronos-store/pull/38) feat: upgrade to cosmos-sdk v0.53.4
- [#22](https://github.com/crypto-org-chain/cronos-store/pull/22) feat: use thread safe cache.
- [#23](https://github.com/crypto-org-chain/cronos-store/pull/23) perf(memiavl): optimize DB.ApplyChangeSet with pending map cache.
- [#10](https://github.com/crypto-org-chain/cronos-store/pull/10) feat: use rocksdb v10.5.1.
- [#24](https://github.com/crypto-org-chain/cronos-store/pull/24) feat(memiavl): add CLI command to dump memiavl changeset.
- [#11](https://github.com/crypto-org-chain/cronos-store/pull/11) fix(memiavl): clone key/values in tree.Get/tree.set when zerocopy is disabled.
- [#6](https://github.com/crypto-org-chain/cronos-store/pull/6) feat(memiavl/client): add CLI command to dump the memiavl root.
- [#7](https://github.com/crypto-org-chain/cronos-store/pull/7) fix: memiavl WriteSnapshotWithContext cancel using wrong ctx.
- [#4](https://github.com/crypto-org-chain/cronos-store/pull/4) feat(versiondb/client): add dump versiondb changeset cmd.
- [#3](https://github.com/crypto-org-chain/cronos-store/pull/3) feat(memiavl): MultiTree add chainId.
- [#1](https://github.com/crypto-org-chain/cronos-store/pull/1) feature: add store, memiavl, versiondb.

