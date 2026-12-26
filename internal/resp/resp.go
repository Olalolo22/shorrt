// Package resp is a small client for the Redis protocol (RESP2), written by
// hand so the project has no dependencies and so the list of commands we rely
// on stays short. Anything that speaks this protocol can be the store.
package resp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

const (
	maxBulk  = 64 << 20 // refuse replies bigger than this instead of trusting the length
	maxArray = 1 << 20
	maxDepth = 8
)

// ServerError is a reply the store sent on purpose, such as "-ERR ...".
// The connection is still in step after one, so it can be reused.
type ServerError string

func (e ServerError) Error() string { return "store said: " + string(e) }

// Nil is how the protocol says "no such value". A MULTI/EXEC that was called
// off because a watched key changed also comes back as Nil.
var Nil = errors.New("nil reply")

// Conn is one connection. It is not safe for use by two goroutines at once.
type Conn struct {
	nc     net.Conn
	r      *bufio.Reader
	w      *bufio.Writer
	reused bool // came from the pool, so the other end may have gone away
	broken bool // failed part way through, so what comes next can't be trusted
}

func newConn(nc net.Conn) *Conn {
	return &Conn{nc: nc, r: bufio.NewReader(nc), w: bufio.NewWriter(nc)}
}

// Send queues a command. Nothing goes on the wire until Flush.
func (c *Conn) Send(args ...string) {
	// bufio.Writer remembers its first error and Flush reports it.
	c.w.WriteByte('*')
	c.w.WriteString(strconv.Itoa(len(args)))
	c.w.WriteString("\r\n")
	for _, a := range args {
		c.w.WriteByte('$')
		c.w.WriteString(strconv.Itoa(len(a)))
		c.w.WriteString("\r\n")
		c.w.WriteString(a)
		c.w.WriteString("\r\n")
	}
}

func (c *Conn) Flush() error {
	if err := c.w.Flush(); err != nil {
		c.broken = true
		return err
	}
	return nil
}

// Receive reads one reply: string, int64, []any, or an error that is Nil, a
// ServerError, or something that breaks the connection.
func (c *Conn) Receive() (any, error) {
	v, err := c.read(0)
	var se ServerError
	if err != nil && err != Nil && !errors.As(err, &se) {
		c.broken = true
	}
	return v, err
}

// Do sends one command and waits for its reply.
func (c *Conn) Do(args ...string) (any, error) {
	c.Send(args...)
	if err := c.Flush(); err != nil {
		return nil, err
	}
	return c.Receive()
}

func (c *Conn) line() (string, error) {
	s, err := c.r.ReadSlice('\n') // capped by the buffer size, so it can't grow forever
	if err != nil {
		return "", err
	}
	if len(s) < 3 || s[len(s)-2] != '\r' {
		return "", fmt.Errorf("bad reply line %q", s)
	}
	return string(s[:len(s)-2]), nil
}

func (c *Conn) read(depth int) (any, error) {
	line, err := c.line()
	if err != nil {
		return nil, err
	}
	rest := line[1:]
	switch line[0] {
	case '+':
		return rest, nil
	case '-':
		return nil, ServerError(rest)
	case ':':
		n, err := strconv.ParseInt(rest, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad number %q", rest)
		}
		return n, nil
	case '$':
		n, err := strconv.Atoi(rest)
		if err != nil || n < -1 || n > maxBulk {
			return nil, fmt.Errorf("bad string length %q", rest)
		}
		if n == -1 {
			return nil, Nil
		}
		b := make([]byte, n+2)
		if _, err := io.ReadFull(c.r, b); err != nil {
			return nil, err
		}
		if b[n] != '\r' || b[n+1] != '\n' {
			return nil, errors.New("string reply was longer than it said")
		}
		return string(b[:n]), nil
	case '*':
		n, err := strconv.Atoi(rest)
		if err != nil || n < -1 || n > maxArray || depth >= maxDepth {
			return nil, fmt.Errorf("bad list length %q", rest)
		}
		if n == -1 {
			return nil, Nil
		}
		out := make([]any, 0, min(n, 1024))
		for range n {
			v, err := c.read(depth + 1)
			var se ServerError
			switch {
			case err == Nil:
				v = nil
			case errors.As(err, &se):
				v = se // one failed item doesn't spoil the rest of the list
			case err != nil:
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, fmt.Errorf("unknown reply type %q", line)
}

// Pool shares a fixed number of connections between many requests.
type Pool struct {
	addr    string
	timeout time.Duration
	slots   chan struct{} // caps how many connections exist at once
	idle    chan *Conn
}

func NewPool(addr string, size int, timeout time.Duration) *Pool {
	return &Pool{addr: addr, timeout: timeout, slots: make(chan struct{}, size), idle: make(chan *Conn, size)}
}

// With hands f a connection. The timeout covers waiting for a free one,
// connecting, and everything f does.
//
// After the store restarts, every idle connection is dead and we only find
// out by using it. So if a reused connection breaks, f runs once more on a
// brand new one. That makes it essential that f is safe to run twice.
func (p *Pool) With(ctx context.Context, f func(*Conn) error) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-ctx.Done():
		return fmt.Errorf("waiting for a store connection: %w", ctx.Err())
	}

	var c *Conn
	select {
	case c = <-p.idle:
		c.reused = true
	default:
	}
	for {
		if c == nil {
			nc, err := (&net.Dialer{}).DialContext(ctx, "tcp", p.addr)
			if err != nil {
				return err
			}
			c = newConn(nc)
		}
		deadline, _ := ctx.Deadline()
		c.nc.SetDeadline(deadline)
		err := f(c)
		if !c.broken {
			p.idle <- c // never blocks: slots caps the number of connections
			return err
		}
		c.nc.Close()
		if !c.reused || ctx.Err() != nil {
			return err
		}
		c = nil
	}
}

// Do runs a single command.
func (p *Pool) Do(ctx context.Context, args ...string) (v any, err error) {
	err = p.With(ctx, func(c *Conn) error {
		var e error
		v, e = c.Do(args...)
		return e
	})
	return v, err
}

// Close drops the idle connections.
func (p *Pool) Close() {
	for {
		select {
		case c := <-p.idle:
			c.nc.Close()
		default:
			return
		}
	}
}
