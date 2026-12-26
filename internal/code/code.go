// Package code makes and checks the short part of a short link.
package code

import (
	"crypto/rand"
	"io"
)

const (
	// Length of every code. 62^7 is about 3.5 trillion.
	Length   = 7
	alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

	// A byte holds 256 values and 256 does not divide by 62. Taking b % 62
	// would make the first 8 characters turn up more often than the rest,
	// so bytes from 248 (62*4) up are thrown away and drawn again.
	limit = 256 - 256%len(alphabet)
)

// New returns a random code from the operating system's secure source, so
// nobody can work out one link from another.
func New() (string, error) { return from(rand.Reader) }

func from(r io.Reader) (string, error) {
	var out [Length]byte
	var buf [Length * 2]byte
	n := 0
	for n < Length {
		if _, err := io.ReadFull(r, buf[:]); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			out[n] = alphabet[int(b)%len(alphabet)]
			if n++; n == Length {
				break
			}
		}
	}
	return string(out[:]), nil
}

// Valid reports whether s could be one of our codes. Checking this first
// means junk requests never reach the store.
func Valid(s string) bool {
	if len(s) != Length {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
			return false
		}
	}
	return true
}
