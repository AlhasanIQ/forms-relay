// Command forms-relay is a multi-site contact-form backend. It validates
// submissions, stores them in SQLite, and delivers each one durably to the
// destinations its routing rules select.
//
//	forms-relay                        serve (the default)
//	forms-relay check                  validate the configuration and print the routing
//	forms-relay requeue [-queued] [destination]
//	                                   retry deliveries that were given up on
//	forms-relay version
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AlhasanIQ/forms-relay/internal/buildinfo"
	"github.com/AlhasanIQ/forms-relay/internal/forms"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(log)
	case "check":
		err = check()
	case "requeue":
		err = requeue(os.Args[2:])
	case "version":
		fmt.Println(buildinfo.Commit)
	default:
		err = fmt.Errorf("unknown command %q (serve, check, requeue, version)", cmd)
	}
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}

func serve(log *slog.Logger) error {
	cfg, err := forms.LoadConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	store, err := forms.OpenStore(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer store.Close()
	srv, err := forms.NewServer(cfg, store, log)
	if err != nil {
		return err
	}
	if len(cfg.Routing.Destinations) == 0 {
		log.Warn("no destinations configured: submissions are stored but not delivered anywhere")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	servers := []*http.Server{{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}}
	if cfg.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/metrics", srv.MetricsHandler)
		servers = append(servers, &http.Server{
			Addr:              cfg.MetricsAddr,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		})
	}

	listenErr := make(chan error, len(servers))
	for _, s := range servers {
		go func() {
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				listenErr <- fmt.Errorf("listen %s: %w", s.Addr, err)
			}
		}()
	}
	var delivering sync.WaitGroup
	delivering.Go(func() { srv.Run(ctx) })
	log.Info("forms-relay started", "commit", buildinfo.Commit, "addr", cfg.Addr,
		"metrics_addr", cfg.MetricsAddr, "sites", strings.Join(srv.SiteNames(), ","),
		"destinations", len(cfg.Routing.Destinations), "routes", len(cfg.Routing.Routes),
		"nats", cfg.NATSURL != "")

	select {
	case <-ctx.Done():
	case err = <-listenErr:
		stop()
	}

	// Stop accepting first, so every submission answered "sent" is committed;
	// then let the dispatcher finish. Whatever it has not delivered stays in
	// the outbox for the next start.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		if serr := s.Shutdown(shutdownCtx); serr != nil {
			log.Warn("shutdown", "addr", s.Addr, "err", serr)
		}
	}
	delivering.Wait()
	return err
}

// check validates the same configuration serve would load, and prints where
// submissions will go, without opening the database or any connection.
func check() error {
	cfg, err := forms.LoadConfig()
	if err != nil {
		return err
	}
	fmt.Print(cfg.Describe())
	return nil
}

func requeue(args []string) error {
	destination, queued := "", false
	for _, arg := range args {
		switch {
		case arg == "-queued" || arg == "--queued":
			queued = true
		case strings.HasPrefix(arg, "-") || destination != "":
			return fmt.Errorf("usage: forms-relay requeue [-queued] [destination]")
		default:
			destination = arg
		}
	}
	store, err := forms.OpenStore(envOr("FORMS_DB_PATH", "data/forms.db"))
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer store.Close()
	n, err := store.Requeue(destination, queued)
	if err != nil {
		return err
	}
	fmt.Printf("requeued %d deliveries\n", n)
	return nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
