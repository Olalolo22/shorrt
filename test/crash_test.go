// Package test runs the real thing: three servers, one store, real traffic,
// and kill -9.
package test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Olalolo22/shorrt/internal/redistest"
	"github.com/Olalolo22/shorrt/internal/store"
)

type node struct {
	bin, addr, store, data string
	cmd                    *exec.Cmd
	log                    *os.File
}

func (n *node) start(t *testing.T) {
	t.Helper()
	n.cmd = exec.Command(n.bin, "-addr", n.addr, "-store", n.store, "-data", n.data, "-base", "http://sho.rt")
	n.cmd.Stdout, n.cmd.Stderr = n.log, n.log
	if err := n.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	redistest.WaitFor(t, n.addr, "GET /-/health HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "HTTP/1.1 200")
}

func (n *node) stop(sig syscall.Signal) {
	n.cmd.Process.Signal(sig)
	n.cmd.Wait()
}

// visitor is a bare HTTP client. Go's own client quietly retries a request
// when a connection dies, which would make our count of requests wrong.
type visitor struct {
	c net.Conn
	r *bufio.Reader
}

func (v *visitor) get(addr, path string) (status int, err error) {
	defer func() {
		if err != nil && v.c != nil {
			v.c.Close()
			v.c = nil
		}
	}()
	if v.c == nil {
		if v.c, err = net.DialTimeout("tcp", addr, time.Second); err != nil {
			v.c = nil
			return 0, errNeverSent
		}
		v.r = bufio.NewReader(v.c)
	}
	v.c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = fmt.Fprintf(v.c, "GET %s HTTP/1.1\r\nHost: sho.rt\r\n\r\n", path); err != nil {
		return 0, err
	}
	resp, err := http.ReadResponse(v.r, nil)
	if err != nil {
		return 0, err
	}
	// Read the body off so the connection can be used again.
	for buf := make([]byte, 512); ; {
		if _, e := resp.Body.Read(buf); e != nil {
			break
		}
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

var errNeverSent = fmt.Errorf("never connected")

func setting(name string, otherwise int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return otherwise
}

// TestKillEverything is the promise of the project in one test. For every
// link: each redirect a visitor received must be counted, and nothing may be
// counted that wasn't a real request.
//
// A visitor whose server died mid-request can't know whether the click was
// written down, so those requests are allowed to go either way.
func TestKillEverything(t *testing.T) {
	kills := setting("KILLS", 6)
	bin := filepath.Join(t.TempDir(), "shorrt")
	if out, err := exec.Command("go", "build", "-o", bin, "../cmd/shorrt").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	db := redistest.Start(t)
	logs, err := os.Create(filepath.Join(t.TempDir(), "servers.log"))
	if err != nil {
		t.Fatal(err)
	}
	var nodes [3]*node
	for i := range nodes {
		nodes[i] = &node{bin: bin, addr: redistest.FreeAddr(t), store: db.Addr, data: t.TempDir(), log: logs}
		nodes[i].start(t)
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			n.stop(syscall.SIGKILL)
		}
	})

	var links [100]struct {
		code            string
		redirected, may atomic.Int64
	}
	for i := range links {
		resp, err := http.Post("http://"+nodes[i%3].addr+"/links", "application/json",
			strings.NewReader(fmt.Sprintf(`{"url":"https://example.com/%d"}`, i)))
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ Code string }
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("creating a link: %d", resp.StatusCode)
		}
		links[i].code = out.Code
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var redirects, unknown, unavailable, missing atomic.Int64
	for range 24 {
		wg.Go(func() {
			var open [3]visitor
			for !stop.Load() {
				n, l := rand.IntN(3), &links[rand.IntN(len(links))]
				status, err := open[n].get(nodes[n].addr, "/"+l.code)
				switch {
				case err == errNeverSent:
					time.Sleep(5 * time.Millisecond)
				case err != nil:
					l.may.Add(1)
					unknown.Add(1)
				case status == http.StatusFound:
					l.redirected.Add(1)
					redirects.Add(1)
				case status == http.StatusServiceUnavailable:
					unavailable.Add(1)
					time.Sleep(5 * time.Millisecond)
				default:
					missing.Add(1) // a 404 here would be a lie: every link exists
				}
			}
		})
	}

	began := time.Now()
	for k := range kills {
		time.Sleep(time.Duration(300+rand.IntN(1500)) * time.Millisecond)
		n := nodes[rand.IntN(3)]
		n.stop(syscall.SIGKILL)
		if k%3 == 2 { // every third time, take the store down as well
			db.Kill()
			time.Sleep(time.Duration(200+rand.IntN(1500)) * time.Millisecond)
			db.Start()
		}
		n.start(t)
	}
	time.Sleep(500 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	took := time.Since(began)

	for _, n := range nodes {
		n.stop(syscall.SIGTERM) // a clean stop ships whatever is left
	}
	s := store.New(db.Addr, 1, time.Second)
	var counted, lost, extra int64
	for i := range links {
		l := &links[i]
		got, err := s.Clicks(t.Context(), l.code)
		if err != nil {
			t.Fatal(err)
		}
		counted += got
		lost += max(0, l.redirected.Load()-got)
		extra += max(0, got-l.redirected.Load()-l.may.Load())
	}
	t.Logf("%d server kills and %d store kills in %.0fs", kills, kills/3, took.Seconds())
	t.Logf("%d redirects received, %d requests cut off mid-air, %d told to try again",
		redirects.Load(), unknown.Load(), unavailable.Load())
	t.Logf("%d clicks counted: %d lost, %d counted twice", counted, lost, extra)
	if lost != 0 || extra != 0 || missing.Load() != 0 {
		b, _ := os.ReadFile(logs.Name())
		t.Errorf("lost %d, extra %d, false 404s %d\nserver logs:\n%s", lost, extra, missing.Load(), b)
	}
	for _, n := range nodes {
		left, _ := filepath.Glob(filepath.Join(n.data, "clicks-*"))
		if len(left) > 1 {
			t.Errorf("clicks left behind in %v", left)
		}
	}
}
