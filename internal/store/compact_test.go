//go:build darwin || linux

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/Git-on-my-level/agentctl/internal/contracts"
	"github.com/Git-on-my-level/agentctl/internal/testutil"
)

// seedFragmentedJournal creates a real journal with executions, a children
// writer certificate stamped with the current txid, and freed pages, so the
// file is much larger than its live data.
func seedFragmentedJournal(t *testing.T) (string, int) {
	t.Helper()
	ctx := context.Background()
	j, _, now := openTestJournal(t)
	for i := 0; i < 12; i++ {
		e := sampleExecution(now)
		e.Labels = []string{fmt.Sprintf("seed-%d", i)}
		if _, _, err := j.CreateExecution(ctx, e, contracts.MutationKey{Scope: "execution:run", Key: fmt.Sprintf("k%d", i), InputDigest: hash('a')}); err != nil {
			t.Fatal(err)
		}
	}
	filler := []byte("zz_compact_filler")
	if err := j.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucket(filler)
		if err != nil {
			return err
		}
		value := bytes.Repeat([]byte("x"), 2048)
		for i := 0; i < 3000; i++ {
			if err := b.Put([]byte(fmt.Sprintf("%08d", i)), value); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.db.Update(func(tx *bbolt.Tx) error { return tx.DeleteBucket(filler) }); err != nil {
		t.Fatal(err)
	}
	// agentctl stores tx IDs and rejects one above tx.ID() as corruption.
	if err := j.db.Update(func(tx *bbolt.Tx) error {
		raw := make([]byte, 16)
		binary.BigEndian.PutUint64(raw, uint64(tx.ID()))
		return tx.Bucket(bMetadata).Put(keyChildrenWriter, raw)
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte("zz_sequence"))
		if err != nil {
			return err
		}
		return b.SetSequence(41)
	}); err != nil {
		t.Fatal(err)
	}
	path := j.path
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	return path, 12
}

type journalDump struct {
	txid    int
	records map[string]string
}

func dumpJournal(t *testing.T, path string) journalDump {
	t.Helper()
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dump := journalDump{records: map[string]string{}}
	var walk func(prefix string, b *bbolt.Bucket) error
	walk = func(prefix string, b *bbolt.Bucket) error {
		dump.records[prefix+"#seq"] = fmt.Sprint(b.Sequence())
		return b.ForEach(func(k, v []byte) error {
			if v == nil {
				return walk(prefix+"/"+string(k), b.Bucket(k))
			}
			dump.records[prefix+"/"+string(k)] = string(v)
			return nil
		})
	}
	if err := db.View(func(tx *bbolt.Tx) error {
		dump.txid = tx.ID()
		for err := range tx.Check() {
			if err != nil {
				return fmt.Errorf("bbolt check: %w", err)
			}
		}
		return tx.ForEach(func(name []byte, b *bbolt.Bucket) error { return walk(string(name), b) })
	}); err != nil {
		t.Fatal(err)
	}
	return dump
}

func fileDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(raw)
}

func workDirFor(t *testing.T) string {
	return filepath.Join(testutil.TempDir(t), "compact-work")
}

func TestCompactApplyPreservesTxidInodeAndRecords(t *testing.T) {
	ctx := context.Background()
	path, executions := seedFragmentedJournal(t)
	before := dumpJournal(t, path)
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	work := workDirFor(t)
	result, err := Compact(ctx, path, CompactOptions{Apply: true, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Applied || result.TxID != uint64(before.txid) || result.CompactedBytes != afterInfo.Size() || afterInfo.Size() >= beforeInfo.Size()/2 || result.ReclaimableBytes != beforeInfo.Size()-afterInfo.Size() {
		t.Fatalf("result=%+v before=%d after=%d", result, beforeInfo.Size(), afterInfo.Size())
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("compaction replaced the journal inode")
	}
	after := dumpJournal(t, path)
	if after.txid < before.txid || after.txid != before.txid {
		t.Fatalf("txid %d, want %d (monotonic and preserved)", after.txid, before.txid)
	}
	if len(after.records) != len(before.records) {
		t.Fatalf("records %d, want %d", len(after.records), len(before.records))
	}
	for k, v := range before.records {
		if after.records[k] != v {
			t.Fatalf("record %q differs after compaction", k)
		}
	}
	// The backup is the exact pre-compaction journal; work files are gone.
	if result.BackupPath == "" || dumpJournal(t, result.BackupPath).txid != before.txid {
		t.Fatalf("backup %q", result.BackupPath)
	}
	entries, _ := os.ReadDir(work)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "journal.db.pre-compact-") {
		t.Fatalf("work dir entries %v", entries)
	}
	// agentctl opens the compacted journal, accepts its stored tx IDs, and
	// commits with the next txid.
	j, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := j.db.View(func(tx *bbolt.Tx) error { _, _, err := childrenWriter(tx); return err }); err != nil {
		t.Fatalf("children writer certificate rejected after compaction: %v", err)
	}
	list, err := j.ListExecutions(ctx, false)
	if err != nil || len(list) != executions {
		t.Fatalf("executions=%d err=%v", len(list), err)
	}
	if _, _, err := j.CreateExecution(ctx, sampleExecution(time.Now()), contracts.MutationKey{}); err != nil {
		t.Fatal(err)
	}
	if err := j.db.View(func(tx *bbolt.Tx) error {
		if tx.ID() <= before.txid {
			return fmt.Errorf("txid after write %d, want > %d", tx.ID(), before.txid)
		}
		_, _, err := childrenWriter(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCompactDryRunChangesNothing(t *testing.T) {
	path, _ := seedFragmentedJournal(t)
	digest := fileDigest(t, path)
	work := workDirFor(t)
	result, err := Compact(context.Background(), path, CompactOptions{WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	if result.Applied || result.BackupPath != "" || result.CompactedBytes == 0 || result.ReclaimableBytes == 0 || result.Keys == 0 || !strings.HasPrefix(result.SHA256, "sha256:") {
		t.Fatalf("result=%+v", result)
	}
	if fileDigest(t, path) != digest {
		t.Fatal("dry run modified the journal")
	}
	if _, err := os.Stat(work); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run left its work dir: %v", err)
	}
}

func TestCompactRefusesWhenJournalCommitsDuringOfflinePhase(t *testing.T) {
	ctx := context.Background()
	commit := func(t *testing.T, path string) {
		j, err := Open(path, Options{})
		if err != nil {
			t.Error(err)
			return
		}
		defer j.Close()
		if _, _, err := j.CreateExecution(ctx, sampleExecution(time.Now()), contracts.MutationKey{}); err != nil {
			t.Error(err)
		}
	}
	t.Run("refused", func(t *testing.T) {
		path, _ := seedFragmentedJournal(t)
		work := workDirFor(t)
		var committed [32]byte
		_, err := Compact(ctx, path, CompactOptions{Apply: true, WorkDir: work, afterOffline: func() {
			commit(t, path)
			committed = fileDigest(t, path)
		}})
		if !errors.Is(err, ErrCompactChanged) {
			t.Fatalf("err=%v", err)
		}
		if fileDigest(t, path) != committed {
			t.Fatal("refused compaction modified the journal")
		}
		if _, err := os.Stat(work); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused compaction left work files: %v", err)
		}
	})
	t.Run("retried", func(t *testing.T) {
		path, executions := seedFragmentedJournal(t)
		var once sync.Once
		result, err := Compact(ctx, path, CompactOptions{Apply: true, WorkDir: workDirFor(t), Attempts: 2, afterOffline: func() { once.Do(func() { commit(t, path) }) }})
		if err != nil || !result.Applied || result.Attempts != 2 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		j, err := Open(path, Options{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		if list, err := j.ListExecutions(ctx, false); err != nil || len(list) != executions+1 {
			t.Fatalf("executions=%d err=%v", len(list), err)
		}
	})
}

// A client that opened the journal and is waiting for the lock while the
// image is written back must lock and write the compacted journal, not an
// unlinked old file.
func TestCompactWaitingWriterWritesCompactedJournal(t *testing.T) {
	ctx := context.Background()
	path, executions := seedFragmentedJournal(t)
	before := dumpJournal(t, path)
	var wg sync.WaitGroup
	result, err := Compact(ctx, path, CompactOptions{Apply: true, WorkDir: workDirFor(t), whileExclusive: func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, err := Open(path, Options{LockTimeout: 30 * time.Second})
			if err != nil {
				t.Error(err)
				return
			}
			defer j.Close()
			if _, _, err := j.CreateExecution(ctx, sampleExecution(time.Now()), contracts.MutationKey{}); err != nil {
				t.Error(err)
			}
		}()
		time.Sleep(100 * time.Millisecond) // the writer is now polling flock
	}})
	if err != nil || !result.Applied {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	wg.Wait()
	after := dumpJournal(t, path)
	if after.txid != before.txid+1 {
		t.Fatalf("txid %d, want %d", after.txid, before.txid+1)
	}
	j, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if list, err := j.ListExecutions(ctx, false); err != nil || len(list) != executions+1 {
		t.Fatalf("executions=%d err=%v", len(list), err)
	}
}

func TestCompactBusyLockLeavesJournalUnchanged(t *testing.T) {
	path, _ := seedFragmentedJournal(t)
	digest := fileDigest(t, path)
	work := workDirFor(t)
	var reader *Journal
	_, err := Compact(context.Background(), path, CompactOptions{Apply: true, WorkDir: work, LockWait: 200 * time.Millisecond, afterOffline: func() {
		var err error
		if reader, err = Open(path, Options{ReadOnly: true}); err != nil {
			t.Fatal(err)
		}
	}})
	if reader != nil {
		reader.Close()
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err=%v", err)
	}
	if fileDigest(t, path) != digest {
		t.Fatal("busy compaction modified the journal")
	}
	if _, err := os.Stat(work); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("busy compaction left work files: %v", err)
	}
}

func TestCompactRejectsSymlinkAndMissingJournal(t *testing.T) {
	path, _ := seedFragmentedJournal(t)
	link := filepath.Join(filepath.Dir(path), "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Compact(context.Background(), link, CompactOptions{}); err == nil {
		t.Fatal("compacted through a symlink")
	}
	if _, err := Compact(context.Background(), filepath.Join(filepath.Dir(path), "missing.db"), CompactOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing journal err=%v", err)
	}
	if _, err := Compact(context.Background(), path, CompactOptions{Attempts: 21}); err == nil {
		t.Fatal("accepted 21 attempts")
	}
}

func TestSetMetaTxidMatchesCommitParity(t *testing.T) {
	for _, txid := range []uint64{1000, 1001} {
		path := filepath.Join(testutil.TempDir(t), "image.db")
		db, err := bbolt.Open(path, 0o600, nil)
		if err != nil {
			t.Fatal(err)
		}
		pageSize := db.Info().PageSize
		if err := db.Update(func(tx *bbolt.Tx) error { _, err := tx.CreateBucket([]byte("b")); return err }); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if err := setMetaTxid(path, pageSize, txid); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		metas, err := readMetas(f, pageSize)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		for i, m := range metas {
			want := txid
			if txid%2 != uint64(i) {
				want = txid - 1
			}
			if !metaValid(m) || binary.LittleEndian.Uint64(m[metaTxidOffset:]) != want || binary.LittleEndian.Uint64(m[0:]) != uint64(i) {
				t.Fatalf("txid %d meta %d invalid", txid, i)
			}
		}
		if dump := dumpJournal(t, path); uint64(dump.txid) != txid {
			t.Fatalf("bbolt reads txid %d, want %d", dump.txid, txid)
		}
		// A commit after the rewrite takes the next ID.
		db, err = bbolt.Open(path, 0o600, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(func(tx *bbolt.Tx) error { return tx.Bucket([]byte("b")).Put([]byte("k"), []byte("v")) }); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if dump := dumpJournal(t, path); uint64(dump.txid) != txid+1 {
			t.Fatalf("txid after commit %d, want %d", dump.txid, txid+1)
		}
		if err := setMetaTxid(path, pageSize, 5); err == nil {
			t.Fatal("lowered a txid")
		}
	}
}

func TestCompactLockWaitHonorsCancellation(t *testing.T) {
	path, _ := seedFragmentedJournal(t)
	writer, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = Compact(ctx, path, CompactOptions{WorkDir: workDirFor(t), LockWait: time.Minute})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Fatalf("err=%v after %s", err, time.Since(start))
	}
}

func TestCompactRejectsSharedWorkDirParent(t *testing.T) {
	path, _ := seedFragmentedJournal(t)
	shared := filepath.Join(testutil.TempDir(t), "shared")
	if err := os.Mkdir(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Compact(context.Background(), path, CompactOptions{Apply: true, WorkDir: filepath.Join(shared, "work")}); !errors.Is(err, ErrPermission) {
		t.Fatalf("err=%v", err)
	}
}

type cloneUnsupported struct{}

func (cloneUnsupported) lock(context.Context, *os.File, bool, time.Duration) error { return nil }
func (cloneUnsupported) unlock(*os.File) error                                     { return nil }
func (cloneUnsupported) clone(string, string) error {
	return errors.New("clone unsupported")
}

func TestSnapshotCopyHonorsCancellation(t *testing.T) {
	dir := testutil.TempDir(t)
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("journal-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	method, err := snapshotJournal(ctx, cloneUnsupported{}, src, dst, int64(len("journal-bytes")))
	if !errors.Is(err, context.Canceled) || method != "" {
		t.Fatalf("method=%q err=%v", method, err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled copy left %s: %v", dst, err)
	}
}

func TestContextReaderHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	reader := contextReader{ctx: ctx, r: &blockAfterFirst{release: release}}
	buf := make([]byte, 4)
	if _, err := reader.Read(buf); err != nil {
		t.Fatal(err)
	}
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := reader.Read(buf)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second read err=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("read ignored cancellation")
	}
}

type blockAfterFirst struct {
	release chan struct{}
	reads   int
}

func (b *blockAfterFirst) Read(p []byte) (int, error) {
	b.reads++
	if b.reads == 1 {
		p[0] = 'x'
		return 1, nil
	}
	<-b.release
	return 0, errors.New("unblocked")
}
