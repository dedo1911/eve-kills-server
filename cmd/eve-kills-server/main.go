// Command eve-kills-server mirrors EVE Online's killmails from zKillboard's
// R2Z2 (the live feed and the daily archive since 2007) into a local
// database and serves them over HTTP.
//
// Every flag can also be set with the environment variable shown in its
// help text; flags win over the environment.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/dedo1911/eve-kills-server/internal/config"
	"github.com/dedo1911/eve-kills-server/internal/ingest"
	"github.com/dedo1911/eve-kills-server/internal/r2z2"
	"github.com/dedo1911/eve-kills-server/internal/server"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	env := &config.Env{}
	var (
		listen          = flag.String("listen", env.String("LISTEN_ADDR", ":8080"), "API address (LISTEN_ADDR)")
		admin           = flag.String("admin", env.String("ADMIN_ADDR", ":9090"), "health and metrics address (ADMIN_ADDR)")
		dataDir         = flag.String("data", env.String("DATA_DIR", "/data/db"), "database directory (DATA_DIR)")
		cacheBytes      = flag.String("cache", env.String("CACHE_BYTES", "256MiB"), "block cache size (CACHE_BYTES)")
		r2z2URL         = flag.String("r2z2", env.String("R2Z2_URL", r2z2.DefaultBaseURL), "R2Z2 base URL (R2Z2_URL)")
		userAgent       = flag.String("user-agent", env.String("USER_AGENT", ""), "User-Agent sent to R2Z2 (USER_AGENT); default names this server and its version")
		live            = flag.Bool("live", env.Bool("LIVE", true), "follow the R2Z2 live feed (LIVE)")
		liveInterval    = flag.Duration("live-interval", env.Duration("LIVE_INTERVAL", 250*time.Millisecond), "least time between two live feed requests (LIVE_INTERVAL)")
		liveStart       = flag.String("live-start", env.String("LIVE_START", "oldest"), "first sequence on an empty database: oldest, latest or a number (LIVE_START)")
		history         = flag.Bool("history", env.Bool("HISTORY", true), "import R2Z2's daily archives (HISTORY)")
		historyInterval = flag.Duration("history-interval", env.Duration("HISTORY_INTERVAL", time.Hour), "time between two checks of the archive totals (HISTORY_INTERVAL)")
		historyPause    = flag.Duration("history-pause", env.Duration("HISTORY_PAUSE", time.Second), "wait between two days of an import (HISTORY_PAUSE)")
		maxBatch        = flag.Int("max-batch", env.Int("MAX_BATCH", server.DefaultMaxBatch), "IDs per batch request (MAX_BATCH)")
		logLevel        = flag.String("log-level", env.String("LOG_LEVEL", "info"), "debug, info, warn or error (LOG_LEVEL)")
		shutdownDelay   = flag.Duration("shutdown-delay", env.Duration("SHUTDOWN_DELAY", 2*time.Second), "wait after SIGTERM before closing listeners (SHUTDOWN_DELAY)")
		showVersion     = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if env.Err != nil {
		return env.Err
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("log-level: %w", err)
	}
	cache, err := config.ParseBytes(*cacheBytes)
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	if *userAgent == "" {
		*userAgent = "eve-kills-server/" + version + " (+https://github.com/dedo1911/eve-kills-server)"
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	memLimit, memSource := config.SetMemoryLimit()
	log.Info("memory limit", "go_limit_bytes", memLimit, "source", memSource)

	start := time.Now()
	st, err := store.Open(*dataDir, store.Options{CacheBytes: int64(cache), Logger: log})
	if err != nil {
		return err
	}
	closeStore := true
	defer func() {
		if !closeStore {
			return
		}
		if err := st.Close(); err != nil {
			log.Error("closing the store", "err", err)
		}
	}()
	next, _, _ := st.Cursor()
	log.Info("store open", "dir", *dataDir, "killmails", st.Total(), "days", len(st.Counts()),
		"next_sequence", next, "took_ms", time.Since(start).Milliseconds(), "version", version)

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	im := ingest.NewMetrics(reg)
	client := &r2z2.Client{
		BaseURL:   *r2z2URL,
		HTTP:      &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 4, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 30 * time.Second}},
		UserAgent: *userAgent,
		Observe:   im.ObserveRequest,
	}

	srv := server.New(server.Options{
		Store:    st,
		Logger:   log,
		Registry: reg,
		Version:  version,
		MaxBatch: *maxBatch,
		Status: func() any {
			next, ok, _ := st.Cursor()
			states, _ := st.DayStates()
			out := map[string]any{
				"live":    map[string]any{"enabled": *live, "next_sequence": nil},
				"history": map[string]any{"enabled": *history, "days_imported": len(states)},
			}
			if ok {
				out["live"].(map[string]any)["next_sequence"] = next
			}
			return out
		},
	})

	var ready atomic.Bool
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok\n"))
	})
	adminMux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
	adminMux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))

	// Request contexts derive from base, so cancelling it at shutdown ends
	// the long polls of /v1/feed.
	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	api := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		BaseContext:       func(net.Listener) context.Context { return base },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// A busy day is 100 MB of JSON Lines.
		WriteTimeout:   5 * time.Minute,
		IdleTimeout:    5 * time.Minute,
		MaxHeaderBytes: 64 << 10,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	adminSrv := &http.Server{
		Addr:              *admin,
		Handler:           adminMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	apiLn, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	adminLn, err := net.Listen("tcp", *admin)
	if err != nil {
		apiLn.Close()
		return err
	}
	errc := make(chan error, 4)
	go func() { errc <- serve(api, apiLn) }()
	go func() { errc <- serve(adminSrv, adminLn) }()
	ready.Store(true)
	log.Info("listening", "addr", apiLn.Addr().String(), "admin", adminLn.Addr().String())

	ingestCtx, stopIngest := context.WithCancel(context.Background())
	defer stopIngest()
	var wg sync.WaitGroup
	if *live {
		l := &ingest.Live{
			Feed: client, Store: st, Log: log.With("component", "live"),
			Interval: *liveInterval, Start: *liveStart, Metrics: im,
		}
		wg.Go(func() {
			if err := l.Run(ingestCtx); err != nil {
				errc <- fmt.Errorf("live feed: %w", err)
			}
		})
	}
	if *history {
		h := &ingest.History{
			Archive: client, Store: st, Log: log.With("component", "history"),
			Interval: *historyInterval, Pause: *historyPause, Metrics: im,
		}
		wg.Go(func() {
			if err := h.Run(ingestCtx); err != nil {
				errc <- fmt.Errorf("history import: %w", err)
			}
		})
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	var runErr error
	select {
	case runErr = <-errc:
		log.Error("stopping", "err", runErr)
	case s := <-sig:
		log.Info("shutting down", "signal", s.String())
	}

	ready.Store(false)
	if runErr == nil {
		time.Sleep(*shutdownDelay)
	}
	stopIngest()
	cancelBase()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := api.Shutdown(ctx); err != nil {
		// A handler may still be reading the store: leave it open. Every
		// write was synced, so exiting without closing loses nothing.
		closeStore = false
		log.Warn("API shutdown", "err", err)
	}
	adminSrv.Shutdown(ctx)
	wg.Wait()
	return runErr
}

func serve(s *http.Server, ln net.Listener) error {
	if err := s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
