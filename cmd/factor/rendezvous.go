package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/connections/page"
	"github.com/cyqlelabs/factor/internal/rendezvous"
)

const rendezvousUsage = `factor rendezvous — the meeting point of a swarm

Agents keep one outbound WebSocket to it; it holds presence, pairing
mailboxes and each swarm's roster, and relays bytes between members of the
same roster. Run it behind a TLS proxy and point agents at it with
swarm.rendezvous (wss://...).

Usage:
  factor rendezvous [flags]

Flags:
`

// runRendezvous serves a rendezvous until ctx ends.
func runRendezvous(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rendezvous", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8740", "address to serve on, behind the TLS proxy")
	data := fs.String("data", filepath.Join(config.Home(), "rendezvous"), "store directory (each swarm's roster head)")
	create := fs.Bool("init", false, "create the store if it does not exist; without it a missing store refuses roster changes")
	rate := fs.Int("rate", 32<<10, "bytes a second one agent may relay, sustained")
	burst := fs.Int("burst", 256<<10, "bytes one agent may relay ahead of the rate")
	daily := fs.Int64("daily", 15<<20, "bytes one agent may relay in a day")
	work := fs.Int("work-bits", rendezvous.DefaultWorkBits, "proof of work a new key or a mailbox owes, in bits")
	perIP := fs.Int("per-ip", 30, "connections one address may open a minute")
	trustProxy := fs.Bool("trust-proxy", false, "read the client address from X-Forwarded-For")
	stun := fs.String("stun", "", "UDP address to tell agents their own address on, like :3478, for the direct path")
	stunHost := fs.String("stun-host", "", "name that leads to --stun, where the one agents connect to leads to a proxy, like stun.example.com")
	pageDir := fs.String("page-dir", "", "folder holding the page for AI apps (make page), to serve at the same address")
	var pages []string
	fs.Func("page", "address of a page for AI apps served elsewhere that may connect, like https://go.example.com (may be repeated)", func(v string) error {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
			return errors.New("give the page's address, like https://go.example.com")
		}
		pages = append(pages, u.Scheme+"://"+u.Host)
		return nil
	})
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), rendezvousUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	srv, err := rendezvous.New(rendezvous.Config{Data: *data, Create: *create, RateBytes: *rate, BurstBytes: *burst,
		DailyBytes: *daily, WorkBits: *work, PerIPMinute: *perIP, TrustProxy: *trustProxy, Pages: pages, STUNHost: *stunHost})
	if err != nil {
		return err
	}
	defer srv.Close()
	handler := srv.Handler()
	if *pageDir != "" {
		site, err := page.Handler(*pageDir)
		if err != nil {
			return fmt.Errorf("--page-dir: %w", err)
		}
		mux := http.NewServeMux()
		mux.Handle("/v1/", handler)
		mux.Handle("/healthz", handler)
		mux.Handle("/", site)
		handler = mux
	}
	hs := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	if *stun != "" {
		addr, err := net.ResolveUDPAddr("udp", *stun)
		if err != nil {
			return fmt.Errorf("--stun: %w", err)
		}
		pc, err := net.ListenUDP("udp", addr)
		if err != nil {
			return fmt.Errorf("--stun: %w", err)
		}
		defer func() { _ = pc.Close() }()
		go func() { _ = srv.ServeSTUN(pc) }()
	}
	slog.Info("factor rendezvous serving", "listen", *listen, "store", *data, "stun", *stun)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
