// Package clicklog makes sure a click is never lost to a slow store or a
// killed server. A click is written to a local file before the visitor is
// redirected, and shipped to the store in the background.
//
// The log is a run of small files, one per batch:
//
//	clicks-<log id>-<batch number>.log
//
// Four rules keep the count right:
//
//  1. Only the newest file is ever written to. Once closed, a file never
//     changes, so sending it again always sends the same clicks.
//  2. Files ship strictly in order, because the store only remembers the last
//     batch number it took from each log.
//  3. The next file exists on disk before the current one ships. The highest
//     number on disk is therefore always ahead of the store, and a restart
//     can't reuse a number the store has already seen.
//  4. The log id is part of the file name. Wipe the folder and you get a new
//     id along with new numbers, never an old id counting from 1 again.
package clicklog

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Apply sends one batch to the store. It must be safe to call again with the
// same batch.
type Apply func(ctx context.Context, logID string, batch uint64, clicks map[string]int64) error

type Log struct {
	dir   string
	id    string
	apply Apply
	lock  *os.File

	missed atomic.Int64 // clicks we failed to write down

	mu    sync.Mutex // guards the fields below
	f     *os.File
	size  int64
	stuck bool // the file has half a record we could not remove

	batch uint64 // number of the current file; only the background loop changes it
}

var fileName = regexp.MustCompile(`^clicks-([0-9a-f]{16})-([0-9]{20})\.log$`)

func name(id string, batch uint64) string { return fmt.Sprintf("clicks-%s-%020d.log", id, batch) }

// Open starts a new file and leaves any from earlier runs to be shipped.
func Open(dir string, apply Apply) (*Log, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Two servers sharing a folder would ship each other's files. The kernel
	// drops this lock when we die, even on kill -9, so it never goes stale.
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("%s is in use by another server: %w", dir, err)
	}
	l := &Log{dir: dir, apply: apply, lock: lock}
	if err := l.start(); err != nil {
		lock.Close()
		return nil, err
	}
	return l, nil
}

func (l *Log) start() error {
	files, err := os.ReadDir(l.dir)
	if err != nil {
		return err
	}
	for _, e := range files {
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if l.id != "" && l.id != m[1] {
			return fmt.Errorf("%s holds files from two different logs", l.dir)
		}
		l.id = m[1]
		n, err := strconv.ParseUint(m[2], 10, 64)
		if err != nil {
			return err
		}
		l.batch = max(l.batch, n)
	}
	if l.id == "" {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return err
		}
		l.id = hex.EncodeToString(b[:])
	}
	// Always a fresh file: the old newest one may end in half a record.
	f, err := l.create(l.batch + 1)
	if err != nil {
		return err
	}
	l.f = f
	l.batch++
	return nil
}

func (l *Log) create(batch uint64) (*os.File, error) {
	path := filepath.Join(l.dir, name(l.id, batch))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	// Flushing a file does not flush its name. The folder needs its own flush
	// or the file can vanish in a power cut, which would break rule 3.
	if err := syncDir(l.dir); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	return f, nil
}

// Add writes one click down. It returns once the operating system has the
// bytes, which is enough to survive this process being killed. Surviving a
// power cut needs a flush to disk, and that happens once a second.
func (l *Log) Add(code string) error {
	if len(code) == 0 || len(code) > 255 {
		return fmt.Errorf("bad code length %d", len(code))
	}
	rec := encode(code)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil || l.stuck {
		l.missed.Add(1)
		return errors.New("click log is not writable")
	}
	if _, err := l.f.Write(rec); err != nil {
		l.missed.Add(1)
		// A full disk can leave half a record. Anything written after it
		// would be unreadable, so cut it off or stop using this file.
		if l.f.Truncate(l.size) != nil {
			l.stuck = true
		}
		return err
	}
	l.size += int64(len(rec))
	return nil
}

// Run closes the current batch and ships every second until ctx ends.
func (l *Log) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var failing bool
	var missed int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		err := errors.Join(l.rotate(), l.ship(ctx))
		if err != nil && !failing && ctx.Err() == nil {
			slog.Warn("clicks are safe on disk but not reaching the store", "err", err)
		} else if err == nil && failing {
			slog.Info("clicks are reaching the store again")
		}
		failing = err != nil
		if n := l.missed.Load(); n != missed {
			slog.Error("could not write clicks to the local log", "missed", n-missed)
			missed = n
		}
	}
}

// Close ships what it can and lets go of the folder. Anything that does not
// make it is picked up on the next start. Call it after Run has returned.
func (l *Log) Close(ctx context.Context) error {
	err := errors.Join(l.rotate(), l.ship(ctx))
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		err = errors.Join(err, l.f.Close())
		l.f = nil
	}
	return errors.Join(err, l.lock.Close())
}

// rotate moves writers onto a new file and flushes the old one to disk.
func (l *Log) rotate() error {
	l.mu.Lock()
	idle := l.size == 0 && !l.stuck
	l.mu.Unlock()
	if idle {
		return nil
	}
	next, err := l.create(l.batch + 1) // slow part, so not under the lock
	if err != nil {
		return err
	}
	l.mu.Lock()
	old := l.f
	l.f, l.size, l.stuck = next, 0, false
	l.mu.Unlock()
	l.batch++
	return errors.Join(old.Sync(), old.Close())
}

// ship sends every closed file, oldest first, and stops at the first failure.
func (l *Log) ship(ctx context.Context) error {
	files, err := os.ReadDir(l.dir)
	if err != nil {
		return err
	}
	var batches []uint64
	for _, e := range files {
		if m := fileName.FindStringSubmatch(e.Name()); m != nil {
			if n, err := strconv.ParseUint(m[2], 10, 64); err == nil && n < l.batch {
				batches = append(batches, n)
			}
		}
	}
	slices.Sort(batches)
	for _, n := range batches {
		path := filepath.Join(l.dir, name(l.id, n))
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		clicks, bad := tally(b)
		if bad > 0 {
			slog.Warn("click log has a damaged end, keeping what is readable", "file", path, "bytes_dropped", bad)
		}
		if len(clicks) > 0 {
			if err := l.apply(ctx, l.id, n, clicks); err != nil {
				return err
			}
		}
		// If we die before this line, the file is sent again next time and
		// the store skips it.
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

// A record is a 4-byte checksum, a length byte and the code: 12 bytes for a
// 7-character code. The checksum covers the length too. That matters because
// a power cut can leave a run of zeros, and a checksum over the code alone
// would accept zeros as an endless list of empty, valid records.
var table = crc32.MakeTable(crc32.Castagnoli)

func encode(code string) []byte {
	b := make([]byte, 5+len(code))
	b[4] = byte(len(code))
	copy(b[5:], code)
	binary.LittleEndian.PutUint32(b, crc32.Checksum(b[4:], table))
	return b
}

// tally counts clicks per code up to the first damaged record, and reports
// how many bytes it had to leave out.
func tally(b []byte) (map[string]int64, int) {
	clicks := map[string]int64{}
	for len(b) >= 5 {
		end := 5 + int(b[4])
		if end > len(b) || crc32.Checksum(b[4:end], table) != binary.LittleEndian.Uint32(b) {
			break
		}
		clicks[string(b[5:end])]++
		b = b[end:]
	}
	return clicks, len(b)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
