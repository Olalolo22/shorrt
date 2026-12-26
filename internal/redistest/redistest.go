// Package redistest runs a throwaway store for tests.
package redistest

import (
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type Store struct {
	Addr string
	dir  string
	cmd  *exec.Cmd
	t    testing.TB
}

// Start runs redis-server on a free port, or skips the test if there is none.
func Start(t testing.TB) *Store {
	t.Helper()
	if _, err := exec.LookPath("redis-server"); err != nil {
		t.Skip("needs redis-server installed")
	}
	s := &Store{Addr: FreeAddr(t), dir: t.TempDir(), t: t}
	s.Start()
	t.Cleanup(s.Kill)
	return s
}

// Start brings the store up on the same port with the same files.
func (s *Store) Start() {
	s.t.Helper()
	host, port, _ := strings.Cut(s.Addr, ":")
	s.cmd = exec.Command("redis-server", "--bind", host, "--port", port, "--dir", s.dir,
		"--save", "", "--appendonly", "yes", "--appendfsync", "everysec")
	if err := s.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	// Accepting connections is not the same as ready. While it reads its data
	// back in, the store answers every command with -LOADING.
	WaitFor(s.t, s.Addr, "PING\r\n", "+PONG")
}

// Kill is kill -9: no goodbye, no final save.
func (s *Store) Kill() {
	if s.cmd != nil {
		s.cmd.Process.Kill()
		s.cmd.Wait()
		s.cmd = nil
	}
}

func FreeAddr(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// WaitFor keeps sending ask until the answer starts with want.
func WaitFor(t testing.TB, addr, ask, want string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			continue
		}
		c.SetDeadline(time.Now().Add(time.Second))
		c.Write([]byte(ask))
		got := make([]byte, len(want))
		_, err = io.ReadFull(c, got)
		c.Close()
		if err == nil && string(got) == want {
			return
		}
	}
	t.Fatalf("nothing ready on %s", addr)
}
