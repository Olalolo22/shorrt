// Package store keeps links and click totals in anything that speaks the
// Redis protocol. It uses eight commands and nothing else:
//
//	PING  GET  SET (with NX)  INCRBY  WATCH  UNWATCH  MULTI  EXEC
//
// That list is the contract the C store has to meet.
package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Olalolo22/shorrt/internal/resp"
)

// ErrNotFound means the store answered and the link does not exist. Any other
// error means we could not find out.
var ErrNotFound = errors.New("no such link")

// errChanged means someone else touched the batch number while we were
// working, so nothing was written.
var errChanged = errors.New("batch number changed under us")

type Store struct{ pool *resp.Pool }

func New(addr string, conns int, timeout time.Duration) *Store {
	return &Store{pool: resp.NewPool(addr, conns, timeout)}
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) Ping(ctx context.Context) error {
	_, err := s.pool.Do(ctx, "PING")
	return err
}

// SaveIfFree stores the link only if nobody has that code. It is one command,
// so two servers picking the same code at the same instant can't both win.
//
// If the reply gets lost, a second try finds the code taken by our own first
// try. The caller then draws a new code, which wastes one and harms nothing.
func (s *Store) SaveIfFree(ctx context.Context, code, url string) (bool, error) {
	_, err := s.pool.Do(ctx, "SET", "link:"+code, url, "NX")
	if err == resp.Nil {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) Lookup(ctx context.Context, code string) (string, error) {
	v, err := s.pool.Do(ctx, "GET", "link:"+code)
	if err == resp.Nil {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	url, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("odd reply for a link: %T", v)
	}
	return url, nil
}

func (s *Store) Clicks(ctx context.Context, code string) (int64, error) {
	v, err := s.pool.Do(ctx, "GET", "clicks:"+code)
	return number(v, err)
}

// ApplyBatch adds one batch of clicks, exactly once.
//
// The store keeps the number of the last batch it took from each log. The
// totals and that number change together in one transaction, so a batch is
// either fully in or not in at all, and a resend is recognised and skipped.
//
// WATCH is what makes a resend safe while the first attempt may still be in
// flight: if that attempt lands between our check and our write, the store
// calls our write off.
func (s *Store) ApplyBatch(ctx context.Context, logID string, batch uint64, clicks map[string]int64) error {
	key := "batch:" + logID
	var err error
	for range 3 {
		err = s.pool.With(ctx, func(c *resp.Conn) error { return apply(c, key, batch, clicks) })
		if err != errChanged {
			break
		}
	}
	return err
}

func apply(c *resp.Conn, key string, batch uint64, clicks map[string]int64) error {
	if _, err := c.Do("WATCH", key); err != nil {
		return err
	}
	last, err := number(c.Do("GET", key))
	if err != nil {
		return err
	}
	if uint64(last) >= batch {
		_, err := c.Do("UNWATCH")
		return err // already in, nothing to do
	}

	c.Send("MULTI")
	for code, n := range clicks {
		c.Send("INCRBY", "clicks:"+code, strconv.FormatInt(n, 10))
	}
	c.Send("SET", key, strconv.FormatUint(batch, 10))
	c.Send("EXEC")
	if err := c.Flush(); err != nil {
		return err
	}
	// Every command gets a reply (+OK, then +QUEUED each) and all of them
	// must be read, or the next user of this connection gets our leftovers.
	var bad error
	for range len(clicks) + 2 {
		if _, err := c.Receive(); err != nil {
			var se resp.ServerError
			if !errors.As(err, &se) {
				return err
			}
			bad = errors.Join(bad, err)
		}
	}
	v, err := c.Receive()
	if err == resp.Nil {
		return errChanged
	}
	if err = errors.Join(bad, err); err != nil {
		return err
	}
	results, ok := v.([]any)
	if !ok || len(results) != len(clicks)+1 {
		return fmt.Errorf("odd reply to a batch: %v", v)
	}
	// The store runs the rest of a transaction even if one line fails, so the
	// batch is in by now. Report it; the next try sees the number and moves on.
	for _, r := range results {
		if se, ok := r.(resp.ServerError); ok {
			bad = errors.Join(bad, se)
		}
	}
	return bad
}

func number(v any, err error) (int64, error) {
	if err == resp.Nil {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	switch v := v.(type) {
	case int64:
		return v, nil
	case string:
		return strconv.ParseInt(v, 10, 64)
	}
	return 0, fmt.Errorf("expected a number, got %T", v)
}
