// Package server is the HTTP side: make a link, follow a link, count clicks.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/Olalolo22/shorrt/internal/code"
	"github.com/Olalolo22/shorrt/internal/store"
)

const maxURL = 2048

type Links interface {
	SaveIfFree(ctx context.Context, code, url string) (bool, error)
	Lookup(ctx context.Context, code string) (string, error)
	Clicks(ctx context.Context, code string) (int64, error)
	Ping(ctx context.Context) error
}

type Clicks interface{ Add(code string) error }

type Server struct {
	links   Links
	clicks  Clicks
	base    *url.URL
	newCode func() (string, error)
}

func New(links Links, clicks Clicks, base *url.URL) *Server {
	return &Server{links: links, clicks: clicks, base: base, newCode: code.New}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /links", s.create)
	mux.HandleFunc("GET /links/{code}", s.stats)
	mux.HandleFunc("GET /{code}", s.follow)
	// These start with "-", which no code can contain. "healthz" has seven
	// letters, so at the top level it would be a perfectly good short code.
	mux.HandleFunc("GET /-/health", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /-/ready", s.ready)
	return mux
}

func (s *Server) follow(w http.ResponseWriter, r *http.Request) {
	c := r.PathValue("code")
	if !code.Valid(c) {
		http.Error(w, "No such link.", http.StatusNotFound)
		return
	}
	target, err := s.links.Lookup(r.Context(), c)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "No such link.", http.StatusNotFound)
		return
	}
	if err != nil {
		s.unavailable(w, r, err)
		return
	}
	// Write the click down first, then redirect. If the write fails the
	// visitor still goes through: a missed count beats a dead link. The log
	// keeps track of misses and reports them.
	if r.Method == http.MethodGet {
		s.clicks.Add(c)
	}
	w.Header().Set("Cache-Control", "no-store") // every click must come back to us
	http.Redirect(w, r, target, http.StatusFound)
}

type linkJSON struct {
	Code   string `json:"code"`
	Short  string `json:"short_url"`
	URL    string `json:"url"`
	Clicks *int64 `json:"clicks,omitempty"`
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*maxURL)).Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, `send JSON like {"url": "https://example.com"}`)
		return
	}
	target, problem := s.check(in.URL)
	if problem != "" {
		fail(w, http.StatusBadRequest, problem)
		return
	}
	// One clash is already rare. Five in a row means something else is wrong.
	for range 5 {
		c, err := s.newCode()
		if err != nil {
			s.unavailable(w, r, err)
			return
		}
		saved, err := s.links.SaveIfFree(r.Context(), c, target)
		if err != nil {
			s.unavailable(w, r, err)
			return
		}
		if saved {
			reply(w, http.StatusCreated, linkJSON{Code: c, Short: s.short(c), URL: target})
			return
		}
	}
	s.unavailable(w, r, errors.New("five clashes in a row"))
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	c := r.PathValue("code")
	if !code.Valid(c) {
		fail(w, http.StatusNotFound, "no such link")
		return
	}
	target, err := s.links.Lookup(r.Context(), c)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "no such link")
		return
	}
	var n int64
	if err == nil {
		n, err = s.links.Clicks(r.Context(), c)
	}
	if err != nil {
		s.unavailable(w, r, err)
		return
	}
	reply(w, http.StatusOK, linkJSON{Code: c, Short: s.short(c), URL: target, Clicks: &n})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if err := s.links.Ping(r.Context()); err != nil {
		s.unavailable(w, r, err)
		return
	}
	w.Write([]byte("ok\n"))
}

// unavailable is for "we could not find out". It must never look like "no
// such link": people and search engines forget a link that returns 404.
func (s *Server) unavailable(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil { // the visitor is still there, so it's our problem
		slog.Debug("unavailable", "path", r.URL.Path, "err", err)
	}
	w.Header().Set("Retry-After", "2")
	fail(w, http.StatusServiceUnavailable, "temporarily unavailable, please try again")
}

func (s *Server) short(c string) string { return s.base.JoinPath(c).String() }

func (s *Server) check(raw string) (target, problem string) {
	if raw == "" || len(raw) > maxURL {
		return "", "url must be between 1 and 2048 characters"
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", "url can't contain spaces"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "url must start with http:// or https://"
	}
	if strings.EqualFold(u.Host, s.base.Host) {
		return "", "that is already one of our links"
	}
	return u.String(), ""
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]string{"error": msg})
}
