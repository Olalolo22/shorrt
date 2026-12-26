package store

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Olalolo22/shorrt/internal/redistest"
)

func TestOnlyOneServerGetsACode(t *testing.T) {
	s := New(redistest.Start(t).Addr, 16, 5*time.Second)
	var won atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			ok, err := s.SaveIfFree(t.Context(), "abcDEF1", "https://example.com")
			if err != nil {
				t.Error(err)
			}
			if ok {
				won.Add(1)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d callers were told the code is theirs", won.Load())
	}
}

func TestMissingIsNotTheSameAsDown(t *testing.T) {
	r := redistest.Start(t)
	s := New(r.Addr, 4, time.Second)
	if _, err := s.Lookup(t.Context(), "nothing"); err != ErrNotFound {
		t.Fatalf("missing link: %v", err)
	}
	r.Kill()
	if _, err := s.Lookup(t.Context(), "nothing"); err == nil || err == ErrNotFound {
		t.Fatalf("dead store: %v", err)
	}
}

// Every idle connection is dead after a restart. Visitors shouldn't be the
// ones to find out.
func TestStoreRestartIsInvisible(t *testing.T) {
	r := redistest.Start(t)
	s := New(r.Addr, 8, time.Second)
	if _, err := s.SaveIfFree(t.Context(), "abcDEF1", "https://example.com"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { s.Lookup(t.Context(), "abcDEF1") })
	}
	wg.Wait()
	r.Kill()
	r.Start()
	for range 20 {
		if u, err := s.Lookup(t.Context(), "abcDEF1"); err != nil || u != "https://example.com" {
			t.Fatalf("after restart: %q, %v", u, err)
		}
	}
}

func TestSameBatchTwiceCountsOnce(t *testing.T) {
	s := New(redistest.Start(t).Addr, 4, time.Second)
	for range 3 {
		if err := s.ApplyBatch(t.Context(), "log1", 7, map[string]int64{"a": 5, "b": 2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ApplyBatch(t.Context(), "log2", 7, map[string]int64{"a": 1}); err != nil {
		t.Fatal(err) // another server's batch 7 is a different batch
	}
	wantClicks(t, s, "a", 6)
	wantClicks(t, s, "b", 2)
}

// The store takes the batch, then the connection dies before we hear back.
func TestLostReplyIsNotCountedTwice(t *testing.T) {
	r := redistest.Start(t)
	var cut atomic.Int64
	cut.Store(3)
	addr := proxy(t, r.Addr, func(client, store net.Conn, data []byte) bool {
		if !bytes.Contains(data, []byte("EXEC")) || cut.Add(-1) < 0 {
			return false
		}
		store.Write(data)
		time.Sleep(50 * time.Millisecond) // let it land, then hang up without passing the reply on
		client.Close()
		return true
	})
	s, direct := New(addr, 1, time.Second), New(r.Addr, 1, time.Second)
	for try := 0; ; try++ {
		if err := s.ApplyBatch(t.Context(), "log", 1, map[string]int64{"a": 1000}); err == nil {
			break
		} else if try == 10 {
			t.Fatal(err)
		}
	}
	if cut.Load() >= 3 {
		t.Fatal("the reply was never cut, so this proved nothing")
	}
	wantClicks(t, direct, "a", 1000)
}

// The nastier one. The first try gets stuck on the network, we give up and
// send again, that works, and THEN the first try arrives.
func TestLateFirstTryIsNotCountedTwice(t *testing.T) {
	r := redistest.Start(t)
	var held atomic.Bool
	release, landed := make(chan struct{}), make(chan struct{})
	addr := proxy(t, r.Addr, func(_, store net.Conn, data []byte) bool {
		if !bytes.Contains(data, []byte("EXEC")) || !held.CompareAndSwap(false, true) {
			return false
		}
		go func() {
			<-release
			store.Write(data)
			time.Sleep(100 * time.Millisecond)
			close(landed)
		}()
		return true
	})
	s, direct := New(addr, 2, 300*time.Millisecond), New(r.Addr, 1, time.Second)
	clicks := map[string]int64{"a": 1000}
	if err := s.ApplyBatch(t.Context(), "log", 1, clicks); err == nil {
		t.Fatal("the first try should have timed out")
	}
	if err := s.ApplyBatch(t.Context(), "log", 1, clicks); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-landed
	wantClicks(t, direct, "a", 1000)
}

func wantClicks(t *testing.T, s *Store, code string, want int64) {
	t.Helper()
	if got, err := s.Clicks(context.Background(), code); err != nil || got != want {
		t.Errorf("clicks for %s: got %d, %v; want %d", code, got, err, want)
	}
}

// proxy sits between us and the store. hook sees what we send and returns
// true if it dealt with it. The store side stays open until the test ends, so
// a held message can still be delivered after we hang up.
func proxy(t *testing.T, to string, hook func(client, store net.Conn, data []byte) bool) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			store, err := net.Dial("tcp", to)
			if err != nil {
				client.Close()
				continue
			}
			t.Cleanup(func() { client.Close(); store.Close() })
			go io.Copy(client, store)
			go func() {
				buf := make([]byte, 64<<10)
				for {
					n, err := client.Read(buf)
					if err != nil {
						return
					}
					if data := bytes.Clone(buf[:n]); !hook(client, store, data) {
						store.Write(data)
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}
