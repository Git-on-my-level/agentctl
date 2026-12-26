package store

// Physical journal compaction (#170). bbolt never shrinks its file: pages freed
// by retention are reused but never returned. Compaction rewrites the journal
// into a dense copy under three constraints:
//
//  1. Preserve the bbolt transaction ID. agentctl stores tx IDs (the children
//     writer certificate and membership stamps) and treats a stored ID above
//     tx.ID() as corruption. bbolt.Compact restarts IDs, so the compacted
//     image's meta pages are rewritten to carry the source transaction ID.
//  2. Keep the inode. Clients open the path and then poll flock on that
//     descriptor. A rename would let a waiting client lock and write the
//     unlinked old file, so the image is written back in place while holding
//     the exclusive lock; waiting clients then map the new content.
//  3. Keep the exclusive lock short. The journal is cloned under a shared lock,
//     compacted and verified with no lock held, and written back under the
//     exclusive lock only if nothing committed since the clone.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.etcd.io/bbolt"
)

const CompactSchemaVersion = 1

var (
	// ErrCompactChanged means a transaction committed between the snapshot and
	// the exclusive write-back. The journal is unchanged; retry when quieter.
	ErrCompactChanged = errors.New("journal committed during offline compaction")
	// ErrCompactUnsupported means this platform cannot compact in place.
	ErrCompactUnsupported = errors.New("journal compaction is unsupported on this platform")
)

// compactCopyFallbackLimit bounds the journal size that may be snapshotted by
// copying (holding the lock for the copy) when the filesystem cannot clone.
const compactCopyFallbackLimit = 256 << 20

const (
	compactDefaultLockWait = 15 * time.Second
	compactMaxAttempts     = 20
	compactTxMaxSize       = 64 << 20
)

// compactRetryDelay separates attempts after a commit refused write-back.
var compactRetryDelay = 2 * time.Second

type CompactOptions struct {
	// Apply writes the verified image back. Without it the journal is never
	// locked exclusively or modified; only work files are created and removed.
	Apply bool
	// WorkDir holds the snapshot, the compacted image and, after apply, the
	// pre-compaction backup. It must be on the journal's filesystem so both
	// snapshots are instant clones. Default: "<journal>.compact".
	WorkDir string
	// LockWait bounds each wait for the shared or exclusive lock.
	LockWait time.Duration
	// Attempts repeats the two-phase cycle when a commit lands during the
	// offline phase (1 through 20; zero means 1).
	Attempts int
	Clock    func() time.Time

	// Test hooks: afterOffline runs before the exclusive lock is requested;
	// whileExclusive runs once the lock is held, before the txid check.
	afterOffline   func()
	whileExclusive func()
}

type CompactResult struct {
	SchemaVersion    int    `json:"schema_version"`
	JournalPath      string `json:"journal_path"`
	Applied          bool   `json:"applied"`
	Attempts         int    `json:"attempts"`
	TxID             uint64 `json:"txid"`
	PageSize         int    `json:"page_size"`
	FileBytes        int64  `json:"file_bytes"`
	CompactedBytes   int64  `json:"compacted_bytes"`
	ReclaimableBytes int64  `json:"reclaimable_bytes"`
	Buckets          int    `json:"buckets"`
	Keys             int    `json:"keys"`
	SHA256           string `json:"sha256"`
	SnapshotMethod   string `json:"snapshot_method"`
	SharedLockMS     int64  `json:"shared_lock_ms"`
	OfflineMS        int64  `json:"offline_ms"`
	ExclusiveLockMS  int64  `json:"exclusive_lock_ms"`
	BackupPath       string `json:"backup_path,omitempty"`
}

// CompactError reports a write-back failure after the journal was modified.
// The backup is a consistent clone of the journal at the snapshot txid.
type CompactError struct {
	BackupPath string
	Err        error
}

func (e *CompactError) Error() string {
	return fmt.Sprintf("%v; journal may be inconsistent: stop agentctl clients and restore %s", e.Err, e.BackupPath)
}
func (e *CompactError) Unwrap() error { return e.Err }

// compactLocker abstracts the platform flock and clone primitives.
type compactLocker interface {
	lock(ctx context.Context, f *os.File, exclusive bool, wait time.Duration) error
	unlock(f *os.File) error
	clone(src, dst string) error
}

// Compact runs the two-phase compaction described at the top of this file.
func Compact(ctx context.Context, path string, options CompactOptions) (CompactResult, error) {
	return compactWith(ctx, path, options, platformCompactLocker)
}

func compactWith(ctx context.Context, path string, options CompactOptions, locker compactLocker) (CompactResult, error) {
	if locker == nil {
		return CompactResult{}, ErrCompactUnsupported
	}
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return CompactResult{}, fmt.Errorf("resolve journal path: %w", err)
	}
	if err := rejectSymlinks(absolute); err != nil {
		return CompactResult{}, err
	}
	if err := verifyOwnerDirectory(filepath.Dir(absolute)); err != nil {
		return CompactResult{}, err
	}
	if _, err := os.Lstat(absolute); errors.Is(err, os.ErrNotExist) {
		return CompactResult{}, ErrNotFound
	}
	if err := verifyOwnerFile(absolute); err != nil {
		return CompactResult{}, err
	}
	if options.LockWait <= 0 {
		options.LockWait = compactDefaultLockWait
	}
	if options.Attempts == 0 {
		options.Attempts = 1
	}
	if options.Attempts < 1 || options.Attempts > compactMaxAttempts {
		return CompactResult{}, fmt.Errorf("compaction attempts must be 1 through %d", compactMaxAttempts)
	}
	if options.Clock == nil {
		options.Clock = time.Now
	}
	workDir := options.WorkDir
	if workDir == "" {
		workDir = absolute + ".compact"
	}
	if workDir, err = filepath.Abs(filepath.Clean(workDir)); err != nil {
		return CompactResult{}, err
	}
	// The work dir holds the image that is written over the journal, so no
	// other user may be able to rename entries in it or its parent.
	if err := rejectSymlinks(workDir); err != nil {
		return CompactResult{}, err
	}
	if parent, err := os.Stat(filepath.Dir(workDir)); err != nil {
		return CompactResult{}, fmt.Errorf("compaction work dir parent: %w", err)
	} else if !parent.IsDir() || parent.Mode().Perm()&0o022 != 0 {
		return CompactResult{}, fmt.Errorf("%w: compaction work dir parent %s must not be group- or world-writable", ErrPermission, filepath.Dir(workDir))
	}
	if _, statErr := os.Stat(workDir); errors.Is(statErr, os.ErrNotExist) {
		// A dry run (or a refused apply) leaves no empty work dir behind.
		defer os.Remove(workDir)
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return CompactResult{}, fmt.Errorf("create compaction work dir: %w", err)
	}
	if err := verifyOwnerDirectory(workDir); err != nil {
		return CompactResult{}, err
	}
	var result CompactResult
	for attempt := 1; ; attempt++ {
		result, err = compactOnce(ctx, absolute, workDir, options, locker)
		result.Attempts = attempt
		if !errors.Is(err, ErrCompactChanged) || attempt >= options.Attempts {
			return result, err
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(compactRetryDelay):
		}
	}
}

func compactOnce(ctx context.Context, path, workDir string, options CompactOptions, locker compactLocker) (result CompactResult, err error) {
	result = CompactResult{SchemaVersion: CompactSchemaVersion, JournalPath: path}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	stamp := options.Clock().UTC().Format("20060102T150405.000000000Z")
	snapshot := filepath.Join(workDir, "journal.db.snapshot-"+stamp)
	image := filepath.Join(workDir, "journal.db.compacted-"+stamp)
	defer os.Remove(snapshot)
	defer os.Remove(image)

	flags := os.O_RDONLY
	if options.Apply {
		flags = os.O_RDWR
	}
	journal, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return result, err
	}
	defer journal.Close()

	// Phase 1: a consistent snapshot under the shared lock (no writer active).
	if err := locker.lock(ctx, journal, false, options.LockWait); err != nil {
		return result, err
	}
	held := time.Now()
	info, err := journal.Stat()
	if err == nil {
		result.FileBytes = info.Size()
		result.SnapshotMethod, err = snapshotJournal(ctx, locker, path, snapshot, info.Size())
	}
	unlockErr := locker.unlock(journal)
	result.SharedLockMS = time.Since(held).Milliseconds()
	if err != nil {
		return result, err
	}
	if unlockErr != nil {
		return result, unlockErr
	}

	// Phase 2: compact and verify the snapshot with no journal lock held.
	offline := time.Now()
	stats, err := compactSnapshot(ctx, snapshot, image)
	result.OfflineMS = time.Since(offline).Milliseconds()
	if err != nil {
		return result, err
	}
	result.TxID, result.PageSize = stats.txid, stats.pageSize
	result.CompactedBytes, result.SHA256 = stats.bytes, stats.sha256
	result.Buckets, result.Keys = stats.buckets, stats.keys
	result.ReclaimableBytes = max(result.FileBytes-result.CompactedBytes, 0)
	if !options.Apply {
		return result, nil
	}
	if options.afterOffline != nil {
		options.afterOffline()
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	// Phase 3: under the exclusive lock, write back only if nothing committed.
	if err := locker.lock(ctx, journal, true, options.LockWait); err != nil {
		return result, err
	}
	locked := time.Now()
	defer func() {
		_ = locker.unlock(journal)
		result.ExclusiveLockMS = time.Since(locked).Milliseconds()
	}()
	if options.whileExclusive != nil {
		options.whileExclusive()
	}
	// A cancelled command must not start the destructive phase; once the
	// overwrite begins it runs to completion.
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := journalUnchanged(journal, snapshot, stats.pageSize); err != nil {
		return result, err
	}
	backup := filepath.Join(workDir, "journal.db.pre-compact-"+stamp)
	if _, err := snapshotJournal(ctx, locker, path, backup, result.FileBytes); err != nil {
		_ = os.Remove(backup)
		return result, fmt.Errorf("backup journal: %w", err)
	}
	// The backup must survive a crash during the overwrite: flush it and its
	// directory entry first, or leave the journal untouched.
	if err := syncPath(backup); err != nil {
		_ = os.Remove(backup)
		return result, fmt.Errorf("sync backup: %w", err)
	}
	if err := syncPath(workDir); err != nil {
		_ = os.Remove(backup)
		return result, fmt.Errorf("sync work dir: %w", err)
	}
	if err := syncPath(filepath.Dir(workDir)); err != nil {
		_ = os.Remove(backup)
		return result, fmt.Errorf("sync work dir parent: %w", err)
	}
	// Last point a cancellation can stop the command without a rewrite.
	if err := ctx.Err(); err != nil {
		_ = os.Remove(backup)
		return result, err
	}
	result.BackupPath = backup
	if err := writeBack(journal, image, stats); err != nil {
		return result, &CompactError{BackupPath: backup, Err: err}
	}
	result.Applied = true
	return result, nil
}

// snapshotJournal clones src to dst, or copies it when the filesystem cannot
// clone and the journal is small enough to copy under the caller's lock.
// The copy observes ctx: it runs while that lock is held.
func snapshotJournal(ctx context.Context, locker compactLocker, src, dst string, size int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	err := locker.clone(src, dst)
	if err == nil {
		return "clone", nil
	}
	if size > compactCopyFallbackLimit {
		return "", fmt.Errorf("clone journal (the work dir must be on the journal's copy-on-write filesystem): %w", err)
	}
	_ = os.Remove(dst)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, contextReader{ctx: ctx, r: in}); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return "", err
	}
	return "copy", out.Close()
}

// contextReader stops a fallback copy between reads when ctx is cancelled.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// syncPath flushes a file or directory (its entries) to stable storage.
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

type compactStats struct {
	txid          uint64
	pageSize      int
	bytes         int64
	sha256        string
	buckets, keys int
}

func compactSnapshot(ctx context.Context, snapshot, image string) (compactStats, error) {
	var stats compactStats
	src, err := bbolt.Open(snapshot, 0o600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return stats, fmt.Errorf("open snapshot: %w", err)
	}
	defer src.Close()
	stats.pageSize = src.Info().PageSize
	if err := src.View(func(tx *bbolt.Tx) error { stats.txid = uint64(tx.ID()); return nil }); err != nil {
		return stats, err
	}
	if stats.txid < 2 {
		return stats, fmt.Errorf("%w: journal transaction id %d is too small to preserve", ErrCorrupt, stats.txid)
	}
	dst, err := bbolt.Open(image, 0o600, &bbolt.Options{NoSync: true, PageSize: stats.pageSize})
	if err != nil {
		return stats, fmt.Errorf("create compacted image: %w", err)
	}
	if err := bbolt.Compact(dst, src, compactTxMaxSize); err != nil {
		dst.Close()
		return stats, fmt.Errorf("compact: %w", err)
	}
	if err := dst.Sync(); err != nil {
		dst.Close()
		return stats, err
	}
	if err := dst.Close(); err != nil {
		return stats, err
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if err := setMetaTxid(image, stats.pageSize, stats.txid); err != nil {
		return stats, fmt.Errorf("preserve txid: %w", err)
	}
	if err := verifyCompacted(ctx, src, image, stats.txid, &stats); err != nil {
		return stats, fmt.Errorf("verify compacted image: %w", err)
	}
	f, err := os.Open(image)
	if err != nil {
		return stats, err
	}
	defer f.Close()
	sum := sha256.New()
	if stats.bytes, err = io.Copy(sum, f); err != nil {
		return stats, err
	}
	stats.sha256 = "sha256:" + hex.EncodeToString(sum.Sum(nil))
	return stats, nil
}

// bbolt meta page layout (page header 16 bytes, then meta): magic@16,
// version@20, page_size@24, flags@28, root@32, freelist@48, pgid@56,
// txid@64, checksum@72 = FNV-64a over [16:72).
const (
	metaMagic       = 0xED0CDAED
	metaVersion     = 2
	metaBytes       = 80
	metaTxidOffset  = 64
	metaCheckOffset = 72
)

func metaChecksum(m []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(m[16:metaCheckOffset])
	return h.Sum64()
}

func metaValid(m []byte) bool {
	return len(m) >= metaBytes && binary.LittleEndian.Uint32(m[16:]) == metaMagic && binary.LittleEndian.Uint32(m[20:]) == metaVersion && binary.LittleEndian.Uint64(m[metaCheckOffset:]) == metaChecksum(m)
}

func readMetas(f *os.File, pageSize int) ([2][]byte, error) {
	var metas [2][]byte
	for i := range metas {
		metas[i] = make([]byte, metaBytes)
		if _, err := f.ReadAt(metas[i], int64(i*pageSize)); err != nil {
			return metas, err
		}
	}
	return metas, nil
}

// setMetaTxid rewrites both meta pages of a freshly compacted image to its
// active meta with the source transaction ID: the page bbolt reads (txid%2)
// carries txid and the other carries txid-1, exactly as after a commit.
func setMetaTxid(path string, pageSize int, txid uint64) (retErr error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); retErr == nil {
			retErr = closeErr
		}
	}()
	metas, err := readMetas(f, pageSize)
	if err != nil {
		return err
	}
	active := -1
	for i, m := range metas {
		if metaValid(m) && (active < 0 || binary.LittleEndian.Uint64(m[metaTxidOffset:]) > binary.LittleEndian.Uint64(metas[active][metaTxidOffset:])) {
			active = i
		}
	}
	if active < 0 {
		return errors.New("compacted image has no valid meta page")
	}
	if current := binary.LittleEndian.Uint64(metas[active][metaTxidOffset:]); current > txid {
		return fmt.Errorf("compacted txid %d exceeds source %d", current, txid)
	}
	for i := range metas {
		m := bytes.Clone(metas[active])
		binary.LittleEndian.PutUint64(m[0:], uint64(i))
		id := txid
		if txid%2 != uint64(i) {
			id = txid - 1
		}
		binary.LittleEndian.PutUint64(m[metaTxidOffset:], id)
		binary.LittleEndian.PutUint64(m[metaCheckOffset:], metaChecksum(m))
		if _, err := f.WriteAt(m, int64(i*pageSize)); err != nil {
			return err
		}
	}
	return f.Sync()
}

// verifyCompacted checks the image's txid and bbolt page structure, then
// compares every bucket, sequence, key and value with the snapshot.
func verifyCompacted(ctx context.Context, src *bbolt.DB, image string, txid uint64, stats *compactStats) error {
	dst, err := bbolt.Open(image, 0o600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return err
	}
	defer dst.Close()
	if dst.Info().PageSize != stats.pageSize {
		return fmt.Errorf("page size %d, want %d", dst.Info().PageSize, stats.pageSize)
	}
	return src.View(func(stx *bbolt.Tx) error {
		return dst.View(func(dtx *bbolt.Tx) error {
			if uint64(dtx.ID()) != txid {
				return fmt.Errorf("txid %d, want %d", dtx.ID(), txid)
			}
			// Drain dtx.Check() to completion before returning: bbolt runs
			// check in a goroutine sending onto an unbuffered channel, so
			// early return leaks the goroutine and races with dst.Close.
			var checkErr error
			for err := range dtx.Check() {
				if err != nil && checkErr == nil {
					checkErr = err
				}
			}
			if checkErr != nil {
				return fmt.Errorf("bbolt check: %w", checkErr)
			}
			var names [][]byte
			if err := stx.ForEach(func(name []byte, _ *bbolt.Bucket) error {
				names = append(names, bytes.Clone(name))
				return nil
			}); err != nil {
				return err
			}
			count := 0
			if err := dtx.ForEach(func([]byte, *bbolt.Bucket) error { count++; return nil }); err != nil {
				return err
			}
			if count != len(names) {
				return fmt.Errorf("top-level buckets %d, want %d", count, len(names))
			}
			for _, name := range names {
				if err := compareCompactBucket(ctx, stx.Bucket(name), dtx.Bucket(name), string(name), stats); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

func compareCompactBucket(ctx context.Context, s, d *bbolt.Bucket, name string, stats *compactStats) error {
	if d == nil {
		return fmt.Errorf("bucket %q missing", name)
	}
	if s.Sequence() != d.Sequence() {
		return fmt.Errorf("bucket %q sequence %d, want %d", name, d.Sequence(), s.Sequence())
	}
	stats.buckets++
	sc, dc := s.Cursor(), d.Cursor()
	sk, sv := sc.First()
	dk, dv := dc.First()
	for n := 0; sk != nil || dk != nil; n++ {
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if !bytes.Equal(sk, dk) || (sv == nil) != (dv == nil) || !bytes.Equal(sv, dv) {
			return fmt.Errorf("bucket %q differs at key %q", name, sk)
		}
		if sv == nil {
			if err := compareCompactBucket(ctx, s.Bucket(sk), d.Bucket(dk), name+"/"+string(sk), stats); err != nil {
				return err
			}
		} else {
			stats.keys++
		}
		sk, sv = sc.Next()
		dk, dv = dc.Next()
	}
	return nil
}

// journalUnchanged proves no transaction committed since the snapshot: both
// meta pages (which carry the txid and root) and the file size must match.
func journalUnchanged(journal *os.File, snapshot string, pageSize int) error {
	snap, err := os.Open(snapshot)
	if err != nil {
		return err
	}
	defer snap.Close()
	want, err := readMetas(snap, pageSize)
	if err != nil {
		return err
	}
	got, err := readMetas(journal, pageSize)
	if err != nil {
		return err
	}
	snapInfo, err := snap.Stat()
	if err != nil {
		return err
	}
	liveInfo, err := journal.Stat()
	if err != nil {
		return err
	}
	if !bytes.Equal(want[0], got[0]) || !bytes.Equal(want[1], got[1]) || snapInfo.Size() != liveInfo.Size() {
		return fmt.Errorf("%w (snapshot txid %d)", ErrCompactChanged, max(binary.LittleEndian.Uint64(want[0][metaTxidOffset:]), binary.LittleEndian.Uint64(want[1][metaTxidOffset:])))
	}
	return nil
}

// writeBack overwrites the locked journal in place with the verified image,
// truncates, syncs, and re-reads the journal against the image digest. Its
// cost is the file system's: on a fragmented, clone-shared APFS journal the
// overwrite and truncate are extent work of seconds per GiB.
func writeBack(journal *os.File, image string, stats compactStats) error {
	in, err := os.Open(image)
	if err != nil {
		return err
	}
	defer in.Close()
	n, err := io.CopyBuffer(io.NewOffsetWriter(journal, 0), in, make([]byte, 8<<20))
	if err != nil {
		return fmt.Errorf("write compacted image: %w", err)
	}
	if n != stats.bytes {
		return fmt.Errorf("wrote %d of %d image bytes", n, stats.bytes)
	}
	if err := journal.Truncate(stats.bytes); err != nil {
		return fmt.Errorf("truncate journal: %w", err)
	}
	if err := journal.Sync(); err != nil {
		return fmt.Errorf("sync journal: %w", err)
	}
	read := sha256.New()
	if _, err := io.CopyBuffer(read, io.NewSectionReader(journal, 0, stats.bytes), make([]byte, 8<<20)); err != nil {
		return fmt.Errorf("re-read journal: %w", err)
	}
	if got := "sha256:" + hex.EncodeToString(read.Sum(nil)); got != stats.sha256 {
		return fmt.Errorf("written journal %s differs from verified image %s", got, stats.sha256)
	}
	return nil
}
