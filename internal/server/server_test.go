package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Olalolo22/shorrt/internal/store"
)

type fake struct {
	links  map[string]string
	down   bool
	clicks []string
	full   bool
}

var errDown = errors.New("down")

func (f *fake) SaveIfFree(_ context.Context, c, u string) (bool, error) {
	if f.down {
		return false, errDown
	}
	if _, taken := f.links[c]; taken {
		return false, nil
	}
	f.links[c] = u
	return true, nil
}

func (f *fake) Lookup(_ context.Context, c string) (string, error) {
	if f.down {
		return "", errDown
	}
	if u, ok := f.links[c]; ok {
		return u, nil
	}
	return "", store.ErrNotFound
}

func (f *fake) Clicks(context.Context, string) (int64, error) { return int64(len(f.clicks)), nil }

func (f *fake) Ping(context.Context) error {
	if f.down {
		return errDown
	}
	return nil
}

func (f *fake) Add(c string) error {
	if f.full {
		return errors.New("disk full")
	}
	f.clicks = append(f.clicks, c)
	return nil
}

func setup() (*fake, *Server) {
	f := &fake{links: map[string]string{"abcDEF1": "https://example.com/a?b=c"}}
	base, _ := url.Parse("https://sho.rt")
	return f, New(f, f, base)
}

func do(s *Server, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func TestFollow(t *testing.T) {
	f, s := setup()
	w := do(s, "GET", "/abcDEF1", "")
	if w.Code != http.StatusFound || w.Header().Get("Location") != "https://example.com/a?b=c" {
		t.Fatalf("%d to %q", w.Code, w.Header().Get("Location"))
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("a remembered redirect would hide clicks from us")
	}
	do(s, "HEAD", "/abcDEF1", "") // link previews and monitors, not a visit
	if len(f.clicks) != 1 {
		t.Errorf("%d clicks, want 1", len(f.clicks))
	}
}

func TestDownIsNotMissing(t *testing.T) {
	f, s := setup()
	for _, p := range []string{"/zzzzzzz", "/short", "/links/zzzzzzz", "/no/such/page"} {
		if w := do(s, "GET", p, ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, w.Code)
		}
	}
	f.down = true
	for _, p := range []string{"/abcDEF1", "/links/abcDEF1", "/-/ready"} {
		w := do(s, "GET", p, "")
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s with the store down: %d, want 503 and a retry hint", p, w.Code)
		}
	}
	if w := do(s, "POST", "/links", `{"url":"https://example.com"}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("create with the store down: %d", w.Code)
	}
	if w := do(s, "GET", "/-/health", ""); w.Code != http.StatusOK {
		t.Errorf("the server itself is fine: %d", w.Code)
	}
	if len(f.clicks) != 0 {
		t.Error("counted a click nobody was redirected for")
	}
}

func TestFullDiskDoesNotStopVisitors(t *testing.T) {
	f, s := setup()
	f.full = true
	if w := do(s, "GET", "/abcDEF1", ""); w.Code != http.StatusFound {
		t.Fatalf("%d", w.Code)
	}
}

func TestClashDrawsAgain(t *testing.T) {
	f, s := setup()
	draws := []string{"abcDEF1", "abcDEF1", "newCode"}
	s.newCode = func() (string, error) { c := draws[0]; draws = draws[1:]; return c, nil }
	w := do(s, "POST", "/links", `{"url":"https://other.com"}`)
	if w.Code != http.StatusCreated || f.links["newCode"] != "https://other.com" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if f.links["abcDEF1"] != "https://example.com/a?b=c" {
		t.Fatal("someone's link was overwritten")
	}
	if !strings.Contains(w.Body.String(), `"short_url":"https://sho.rt/newCode"`) {
		t.Error(w.Body)
	}
}

func TestWhatWeRefuse(t *testing.T) {
	_, s := setup()
	for _, body := range []string{
		``, `{}`, `{"url":""}`, `{"url":"example.com"}`, `{"url":"javascript:alert(1)"}`,
		`{"url":"ftp://example.com"}`, `{"url":"http://"}`, `{"url":"https://a.com/x y"}`,
		`{"url":"https://a.com/\r\nSet-Cookie: x=1"}`, `{"url":"https://SHO.rt/abcDEF1"}`,
		`{"url":"https://a.com/` + strings.Repeat("a", 3000) + `"}`,
		`{"url":"https://a.com/` + strings.Repeat("a", 30000) + `"}`,
	} {
		if w := do(s, "POST", "/links", body); w.Code != http.StatusBadRequest {
			t.Errorf("%.60s: %d, want 400", body, w.Code)
		}
	}
}
