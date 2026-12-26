package test

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Olalolo22/shorrt/internal/clicklog"
	"github.com/Olalolo22/shorrt/internal/redistest"
	"github.com/Olalolo22/shorrt/internal/resp"
	"github.com/Olalolo22/shorrt/internal/server"
	"github.com/Olalolo22/shorrt/internal/store"
)

type counter func(code string) error

func (f counter) Add(code string) error { return f(code) }

// TestCompare races our click log against the simplest thing that works:
// adding one to a number in the store before every redirect.
// COMPARE=1 go test ./test -run Compare -v
func TestCompare(t *testing.T) {
	if os.Getenv("COMPARE") == "" {
		t.Skip("set COMPARE=1 to run")
	}
	db := redistest.Start(t)
	for _, place := range []struct {
		name string
		addr string
	}{
		{"store on the same machine", db.Addr},
		{"store 1ms away", slow(t, db.Addr, time.Millisecond)},
	} {
		links := store.New(place.addr, 64, 2*time.Second)
		if _, err := links.SaveIfFree(t.Context(), "abcDEF1", "https://example.com"); err != nil {
			t.Fatal(err)
		}
		pool := resp.NewPool(place.addr, 64, 2*time.Second)
		ways := []struct {
			name string
			add  counter
		}{
			{"count in the store first", func(c string) error {
				_, err := pool.Do(context.Background(), "INCRBY", "clicks:"+c, "1")
				return err
			}},
		}
		l, err := clicklog.Open(t.TempDir(), store.New(place.addr, 1, 5*time.Second).ApplyBatch)
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		go l.Run(ctx)
		ways = append(ways, struct {
			name string
			add  counter
		}{"write to the local log", l.Add})

		base, _ := url.Parse("http://sho.rt")
		for range 2 { // twice, to see how steady the numbers are
			for _, way := range ways {
				srv := httptest.NewServer(server.New(links, way.add, base).Handler())
				rate, p50, p99 := load(t, srv.Listener.Addr().String(), 32, 5*time.Second)
				srv.Close()
				t.Logf("%-26s %-25s %6.0f redirects/s   typical %5.2fms   slowest 1%% over %5.2fms",
					place.name, way.name, rate, ms(p50), ms(p99))
			}
		}
		stop()
	}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func load(t *testing.T, addr string, visitors int, d time.Duration) (rate float64, p50, p99 time.Duration) {
	var mu sync.Mutex
	var all []time.Duration
	var wg sync.WaitGroup
	end := time.Now().Add(d)
	for range visitors {
		wg.Go(func() {
			var v visitor
			var mine []time.Duration
			for time.Now().Before(end) {
				t0 := time.Now()
				if status, err := v.get(addr, "/abcDEF1"); err != nil || status != 302 {
					t.Error(fmt.Errorf("%d %v", status, err))
					return
				}
				mine = append(mine, time.Since(t0))
			}
			mu.Lock()
			all = append(all, mine...)
			mu.Unlock()
		})
	}
	wg.Wait()
	slices.Sort(all)
	return float64(len(all)) / d.Seconds(), all[len(all)/2], all[len(all)*99/100]
}

// slow forwards to the store, holding every reply back by d.
func slow(t *testing.T, to string, d time.Duration) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	pipe := func(dst, src net.Conn, wait time.Duration) {
		buf := make([]byte, 64<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				dst.Close()
				return
			}
			time.Sleep(wait)
			dst.Write(buf[:n])
		}
	}
	go func() {
		for {
			a, err := l.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", to)
			if err != nil {
				a.Close()
				continue
			}
			go pipe(b, a, 0)
			go pipe(a, b, d)
		}
	}()
	return l.Addr().String()
}
