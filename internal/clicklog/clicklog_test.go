package clicklog

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

// ledger is a stand-in store that follows the real one's rule: one batch
// number remembered per log, and anything not newer is ignored.
type ledger struct {
	total map[string]int64
	last  map[string]uint64
	down  bool
}

func newLedger() *ledger { return &ledger{total: map[string]int64{}, last: map[string]uint64{}} }

func (l *ledger) apply(_ context.Context, id string, batch uint64, clicks map[string]int64) error {
	if l.down {
		return errors.New("store is down")
	}
	if batch <= l.last[id] {
		return nil
	}
	l.last[id] = batch
	for c, n := range clicks {
		l.total[c] += n
	}
	return nil
}

func open(t *testing.T, dir string, s *ledger) *Log {
	t.Helper()
	l, err := Open(dir, s.apply)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func add(t *testing.T, l *Log, code string, n int) {
	t.Helper()
	for range n {
		if err := l.Add(code); err != nil {
			t.Fatal(err)
		}
	}
}

func beat(t *testing.T, l *Log) {
	t.Helper()
	if err := errors.Join(l.rotate(), l.ship(t.Context())); err != nil {
		t.Fatal(err)
	}
}

// crash lets go of the folder the way kill -9 would: nothing is finished off.
func crash(l *Log) { l.lock.Close(); l.f.Close() }

func want(t *testing.T, s *ledger, code string, n int64) {
	t.Helper()
	if s.total[code] != n {
		t.Errorf("%s: counted %d, want %d", code, s.total[code], n)
	}
}

func TestClicksSurviveACrash(t *testing.T) {
	dir, s := t.TempDir(), newLedger()
	l := open(t, dir, s)
	add(t, l, "abcDEF1", 10)
	beat(t, l)
	add(t, l, "abcDEF1", 5) // written down but never shipped
	crash(l)

	l = open(t, dir, s)
	add(t, l, "abcDEF1", 1)
	beat(t, l)
	want(t, s, "abcDEF1", 16)
}

// Everything has shipped and every old file is gone. If a restart began again
// at batch 1, the store would take all new clicks for old news and drop them.
func TestRestartNeverReusesABatchNumber(t *testing.T) {
	dir, s := t.TempDir(), newLedger()
	for range 5 {
		l := open(t, dir, s)
		add(t, l, "abcDEF1", 3)
		beat(t, l)
		crash(l)
	}
	want(t, s, "abcDEF1", 15)
}

func TestWipedFolderStillCounts(t *testing.T) {
	s := newLedger()
	for range 3 {
		l := open(t, t.TempDir(), s)
		add(t, l, "abcDEF1", 4)
		beat(t, l)
		crash(l)
	}
	want(t, s, "abcDEF1", 12)
}

// Killed after the store said yes but before the file was removed.
func TestShippedButNotRemoved(t *testing.T) {
	dir, s := t.TempDir(), newLedger()
	l := open(t, dir, s)
	add(t, l, "abcDEF1", 10)
	path := filepath.Join(dir, name(l.id, l.batch))
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	beat(t, l)
	crash(l)
	if err := os.WriteFile(path, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	l = open(t, dir, s)
	beat(t, l)
	want(t, s, "abcDEF1", 10)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("the file should have been cleaned up")
	}
}

func TestStoreDownThenBack(t *testing.T) {
	dir, s := t.TempDir(), newLedger()
	l := open(t, dir, s)
	s.down = true
	for range 5 {
		add(t, l, "abcDEF1", 2)
		if errors.Join(l.rotate(), l.ship(t.Context())) == nil {
			t.Fatal("shipping to a dead store should fail")
		}
	}
	s.down = false
	beat(t, l)
	want(t, s, "abcDEF1", 10)
}

// Cut the file at every possible byte, as a power cut might.
func TestTornEnd(t *testing.T) {
	var whole []byte
	const clicks = 20
	for range clicks {
		whole = append(whole, encode("abcDEF1")...)
	}
	size := len(whole) / clicks
	for cut := range len(whole) + 1 {
		got, bad := tally(whole[:cut])
		if got["abcDEF1"] != int64(cut/size) || bad != cut%size {
			t.Fatalf("cut at %d: counted %d and dropped %d bytes", cut, got["abcDEF1"], bad)
		}
	}
}

func TestZerosAreNotClicks(t *testing.T) {
	b := append(encode("abcDEF1"), make([]byte, 4096)...)
	got, bad := tally(b)
	if len(got) != 1 || got["abcDEF1"] != 1 || bad != 4096 {
		t.Fatalf("got %v, dropped %d", got, bad)
	}
}

// Run the disk out of space part way through a record, then free some up.
func TestFullDiskLeavesNoHalfRecord(t *testing.T) {
	signal.Ignore(syscall.SIGXFSZ)
	dir, s := t.TempDir(), newLedger()
	l := open(t, dir, s)
	add(t, l, "abcDEF1", 8) // 96 bytes

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 100, Max: old.Max}); err != nil {
		t.Fatal(err)
	}
	err := l.Add("abcDEF1") // only 4 of its 12 bytes fit
	if e := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); e != nil {
		t.Fatal(e)
	}
	if err == nil || l.missed.Load() != 1 {
		t.Fatalf("the write should have failed and been noted: %v, missed %d", err, l.missed.Load())
	}
	add(t, l, "abcDEF1", 3)
	beat(t, l)
	want(t, s, "abcDEF1", 11)
}

func TestTwoServersCantShareAFolder(t *testing.T) {
	dir, s := t.TempDir(), newLedger()
	l := open(t, dir, s)
	if _, err := Open(dir, s.apply); err == nil {
		t.Fatal("a second server got in")
	}
	crash(l)
	crash(open(t, dir, s)) // and the lock goes away with its owner
}

func TestManyWritersWhileFilesSwap(t *testing.T) {
	dir, s := t.TempDir(), newLedger()
	l := open(t, dir, s)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 5000 {
				if err := l.Add("abcDEF1"); err != nil {
					t.Error(err)
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		beat(t, l)
	}
	beat(t, l)
	want(t, s, "abcDEF1", 40000)
}

func BenchmarkAdd(b *testing.B) {
	l, err := Open(b.TempDir(), newLedger().apply)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		l.Add("abcDEF1")
	}
}

// What waiting for the disk on every click would cost.
func BenchmarkAddAndFlush(b *testing.B) {
	l, err := Open(b.TempDir(), newLedger().apply)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		l.Add("abcDEF1")
		l.f.Sync()
	}
}
