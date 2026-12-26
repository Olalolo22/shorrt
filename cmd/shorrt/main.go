// Command shorrt runs one copy of the URL shortener. Run as many as you
// like against the same store, each with its own -data folder.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Olalolo22/shorrt/internal/clicklog"
	"github.com/Olalolo22/shorrt/internal/server"
	"github.com/Olalolo22/shorrt/internal/store"
)

func main() {
	if err := run(); err != nil {
		slog.Error("stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:8080", "address to listen on")
	storeAddr := flag.String("store", "127.0.0.1:6379", "address of the store")
	data := flag.String("data", "data", "folder for this server's click log")
	base := flag.String("base", "http://127.0.0.1:8080", "what short links start with")
	flag.Parse()

	baseURL, err := url.Parse(*base)
	if err != nil || baseURL.Host == "" {
		return errors.New("-base must be a full address such as https://sho.rt")
	}

	// Visitors get a short timeout: an error now beats a page that hangs.
	// Shipping gets its own connection and more patience, and can never use
	// up the connections visitors need.
	links := store.New(*storeAddr, 64, 500*time.Millisecond)
	defer links.Close()
	shipping := store.New(*storeAddr, 1, 5*time.Second)
	defer shipping.Close()

	clicks, err := clicklog.Open(*data, shipping.ApplyBatch)
	if err != nil {
		return err
	}
	loop, stopLoop := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() { defer close(loopDone); clicks.Run(loop) }()

	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.New(links, clicks, baseURL).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
	}
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("ready", "addr", *addr, "store", *storeAddr, "data", *data)

	select {
	case err = <-failed:
	case <-stop.Done():
		slog.Info("finishing requests in progress")
		err = nil
	}
	// Let requests finish first, since they still write clicks. Then ship.
	end, cancelEnd := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelEnd()
	err = errors.Join(err, srv.Shutdown(end))
	stopLoop()
	<-loopDone
	if e := clicks.Close(end); e != nil {
		slog.Warn("some clicks were not shipped, they will go out on the next start", "err", e)
	}
	return err
}
