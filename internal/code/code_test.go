package code

import (
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
)

func TestNewIsValid(t *testing.T) {
	for range 10000 {
		c, err := New()
		if err != nil {
			t.Fatal(err)
		}
		if !Valid(c) {
			t.Fatalf("made a code we would reject: %q", c)
		}
	}
}

func TestValid(t *testing.T) {
	for s, want := range map[string]bool{
		"abcDEF1": true, "0000000": true, "": false, "abc": false,
		"abcDEF12": false, "abc-EF1": false, "abc/EF1": false, "abcé12": false,
	} {
		if Valid(s) != want {
			t.Errorf("Valid(%q) = %v, want %v", s, !want, want)
		}
	}
}

// Every character should turn up equally often. With b % 62 and no redraw,
// the first 8 characters would be 25% more common and this test fails.
func TestNoFavouriteCharacters(t *testing.T) {
	const codes = 200000
	var seen [256]int
	for range codes {
		c, err := New()
		if err != nil {
			t.Fatal(err)
		}
		for i := range len(c) {
			seen[c[i]]++
		}
	}
	want := float64(codes*Length) / float64(len(alphabet))
	for i := range len(alphabet) {
		if got := float64(seen[alphabet[i]]); math.Abs(got-want)/want > 0.05 {
			t.Errorf("%q turned up %.0f times, expected about %.0f", alphabet[i], got, want)
		}
	}
}

// Checks the clash estimate in DECISIONS.md by making a million codes over
// and over. Slow, so it only runs when asked: CLASH=1 go test -run Clash -v
func TestClashRate(t *testing.T) {
	if os.Getenv("CLASH") == "" {
		t.Skip("set CLASH=1 to run")
	}
	const rounds, links = 1000, 1_000_000
	space := uint64(math.Pow(62, Length))
	buf := make([]uint64, links)
	withClash, total := 0, 0
	for range rounds {
		for i := range buf {
			buf[i] = rand.Uint64N(space)
		}
		slices.Sort(buf)
		n := 0
		for i := 1; i < links; i++ {
			if buf[i] == buf[i-1] {
				n++
			}
		}
		if total += n; n > 0 {
			withClash++
		}
	}
	t.Logf("%d of %d rounds of %d links had any clash (%.1f%%), %d clashes in all",
		withClash, rounds, links, 100*float64(withClash)/rounds, total)
}
