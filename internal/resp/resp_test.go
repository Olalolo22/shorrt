package resp

import (
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
)

func reading(s string) *Conn {
	a, b := net.Pipe()
	go func() { b.Write([]byte(s)); b.Close() }()
	a.SetDeadline(time.Now().Add(5 * time.Second))
	return newConn(a)
}

func TestReplies(t *testing.T) {
	for in, want := range map[string]any{
		"+OK\r\n":                       "OK",
		":-42\r\n":                      int64(-42),
		"$5\r\nab\r\nc\r\n":             "ab\r\nc", // a string may contain line breaks
		"$0\r\n\r\n":                    "",
		"*0\r\n":                        []any{},
		"*3\r\n:1\r\n$-1\r\n-ERR x\r\n": []any{int64(1), nil, ServerError("ERR x")},
	} {
		c := reading(in)
		if got, err := c.Receive(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %#v, %v; want %#v", in, got, err, want)
		} else if c.broken {
			t.Errorf("%q: connection should still be usable", in)
		}
	}
}

func TestStoreErrorsKeepTheConnection(t *testing.T) {
	for _, in := range []string{"-LOADING wait\r\n", "$-1\r\n", "*-1\r\n"} {
		c := reading(in)
		if _, err := c.Receive(); err == nil || c.broken {
			t.Errorf("%q: err %v, broken %v", in, err, c.broken)
		}
	}
}

func TestGarbageBreaksTheConnection(t *testing.T) {
	for _, in := range []string{
		"", "\r\n", "+OK\n", "?x\r\n", ":abc\r\n", "$x\r\n", "$-2\r\n", "$999999999999\r\n",
		"$3\r\nab", "$2\r\nabcd", "*99999999\r\n", "*2\r\n:1\r\n",
		strings.Repeat("*1\r\n", 100) + ":1\r\n", "+" + strings.Repeat("a", 1<<16) + "\r\n",
	} {
		c := reading(in)
		if v, err := c.Receive(); err == nil || !c.broken {
			t.Errorf("%.20q: got %v, %v, broken %v; want a broken connection", in, v, err, c.broken)
		}
	}
}
