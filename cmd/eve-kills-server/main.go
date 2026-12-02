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
	"golang.org/x/time/rate"

	"github.com/dedo1911/eve-kills-server/internal/config"
	"github.com/dedo1911/eve-kills-server/internal/ingest"
	"github.com/dedo1911/eve-kills-server/internal/names"
	"github.com/dedo1911/eve-kills-server/internal/r2z2"
	"github.com/dedo1911/eve-kills-server/internal/server"
	"github.com/dedo1911/eve-kills-server/internal/store"
	"github.com/dedo1911/eve-kills-server/internal/wk"
	"github.com/dedo1911/eve-kills-server/internal/zkbprices"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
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
		liveStart       = flag.String("live-start", env.String("LIVE_START", "latest"), "first sequence on an empty database: latest (and backfill the rest), oldest or a number (LIVE_START)")
		backfill        = flag.Bool("backfill", env.Bool("BACKFILL", true), "on a database started at the head of the feed, read the files R2Z2 had already published (BACKFILL)")
		r2z2Rate        = flag.Float64("r2z2-rate", env.Float("R2Z2_RATE", 2), "requests a second to R2Z2, all of them (R2Z2_RATE); count on 10 per IP, shared with everything behind it (zKillboard says 15)")
		r2z2Block       = flag.Duration("r2z2-block", env.Duration("R2Z2_BLOCK", 15*time.Minute), "hold every R2Z2 request this long after a 403 or 429 (R2Z2_BLOCK)")
		r2z2IdleWait    = flag.Duration("r2z2-idle-wait", env.Duration("R2Z2_IDLE_WAIT", 6*time.Second), "wait after a 404 at the head of the live feed (R2Z2_IDLE_WAIT): at least 6s, 6s times the replicas behind one IP (R2Z2 bans an IP for excessive 404s)")
		readyAfterHist  = flag.Bool("ready-after-history", env.Bool("READY_AFTER_HISTORY", true), "report ready only once the history import has finished a pass (READY_AFTER_HISTORY)")
		compatAddr      = flag.String("compat", env.String("COMPAT_ADDR", ":4004"), "wanderer-kills-compatible API address, empty to disable (COMPAT_ADDR)")
		esiURL          = flag.String("esi", env.String("ESI_URL", "https://esi.evetech.net"), "ESI base URL, for the names of the compatible API (ESI_URL)")
		esiRate         = flag.Float64("esi-rate", env.Float("ESI_RATE", 10), "requests a second to ESI for names and tickers (ESI_RATE)")
		sdeURL          = flag.String("sde", env.String("SDE_URL", "http://eve-sde-server.dedo1911.svc.cluster.local:8080"), "eve-sde-server base URL, for ship names, empty to leave them out (SDE_URL)")
		history         = flag.Bool("history", env.Bool("HISTORY", true), "import R2Z2's daily archives (HISTORY)")
		values          = flag.Bool("values", env.Bool("VALUES", true), "compute zKillboard's values for archived killmails and the price of every item line of every killmail; needs SDE_URL (VALUES)")
		zkbURL          = flag.String("zkb", env.String("ZKB_URL", zkbprices.DefaultBaseURL), "zKillboard base URL, for its price history (ZKB_URL)")
		zkbRate         = flag.Float64("zkb-rate", env.Float("ZKB_RATE", 1), "requests a second to zKillboard's price API (ZKB_RATE)")
		fullBefore      = flag.String("values-full-history-before", env.String("VALUES_FULL_HISTORY_BEFORE", "2023-06-21"), "price killmails before this day (YYYY-MM-DD) with the whole history, as zKillboard recalculated them (VALUES_FULL_HISTORY_BEFORE)")
		zkbBlock        = flag.Duration("zkb-block", env.Duration("ZKB_BLOCK", 15*time.Minute), "hold price requests this long after a 429 without Retry-After, four times as long after a 403 (ZKB_BLOCK)")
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
	// zKillboard documents 15 a second per IP and we don't trust it, so the
	// budget is 10; R2Z2 also bans an IP that asks again too soon after a
	// 404 (README, How the data gets in).
	if *r2z2Rate <= 0 || *r2z2Rate > 10 {
		return fmt.Errorf("r2z2-rate %v: want more than 0 and at most 10", *r2z2Rate)
	}
	if *r2z2IdleWait < 6*time.Second {
		return fmt.Errorf("r2z2-idle-wait %v: want at least 6s", *r2z2IdleWait)
	}
	client := &r2z2.Client{
		BaseURL:   *r2z2URL,
		HTTP:      &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 4, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 30 * time.Second}},
		UserAgent: *userAgent,
		Observe:   im.ObserveRequest,
		// Burst 1: never more than the rate in any second.
		Limiter:  rate.NewLimiter(rate.Limit(*r2z2Rate), 1),
		BlockFor: *r2z2Block,
	}

	// Ready once the history import finished a pass, so a replica that is
	// rebuilding its database stays out of the Service while the other
	// answers. A finished pass is stored: a restart is ready at once.
	var historyDone atomic.Bool
	if !*history || !*readyAfterHist {
		historyDone.Store(true)
	}
	historyReady := func() bool {
		if historyDone.Load() {
			return true
		}
		if _, ok, err := st.HistorySynced(); err == nil && ok {
			historyDone.Store(true)
			return true
		}
		return false
	}

	// Names for the compatible API and the lists of /stats/alltime.
	resolver := &names.Resolver{
		Store: st, ESI: *esiURL, SDE: *sdeURL, UserAgent: *userAgent,
		Log: log.With("component", "names"), Limiter: rate.NewLimiter(rate.Limit(*esiRate), 1),
		Metrics: names.NewMetrics(reg),
	}

	// Ship type groups for /stats/history, loaded apart from the value loop
	// so the endpoint works with VALUES off.
	var typeGroups atomic.Pointer[map[int32]int32]
	// Constellations and regions for the activity heatmap, loaded the same
	// way.
	var geography atomic.Pointer[zkbvalue.Geography]
	srv := server.New(server.Options{
		Geography: geography.Load,
		TypeGroups: func() map[int32]int32 {
			if m := typeGroups.Load(); m != nil {
				return *m
			}
			return nil
		},
		Names:    resolver,
		Store:    st,
		Logger:   log,
		Registry: reg,
		Version:  version,
		MaxBatch: *maxBatch,
		Status: func() any {
			liveState := map[string]any{"enabled": *live, "next_sequence": nil}
			if next, ok, _ := st.Cursor(); ok {
				liveState["next_sequence"] = next
			}
			backfillState := map[string]any{"enabled": *backfill, "next_sequence": nil, "end_sequence": nil}
			if next, end, ok, _ := st.Backfill(); ok {
				backfillState["next_sequence"], backfillState["end_sequence"] = next, end
				backfillState["done"] = next >= end && next != 0
			}
			states, _ := st.DayStates()
			historyState := map[string]any{"enabled": *history, "days_imported": len(states), "last_finished_pass": nil}
			if t, ok, _ := st.HistorySynced(); ok {
				historyState["last_finished_pass"] = t
			}
			indexState := map[string]any{"complete": st.IndexComplete()}
			if ist, err := st.IndexState(); err == nil && !ist.Done {
				indexState["backfill_after_killmail_id"] = ist.After
			}
			searchState := map[string]any{"complete": st.SearchIndexComplete()}
			if sst, err := st.SearchIndexState(); err == nil && !sst.Done {
				searchState["backfill_after_killmail_id"] = sst.After
			}
			valuesState := map[string]any{"enabled": *values && *sdeURL != ""}
			if vst, err := st.ValuesState(); err == nil {
				valuesState["complete"] = vst.Done
				if !vst.Done {
					valuesState["walk_after_killmail_id"] = vst.After
				}
			}
			pricesState := map[string]any{"enabled": *values && *sdeURL != "", "pending": st.PricesPending()}
			if pst, err := st.PricesState(); err == nil {
				pricesState["complete"] = pst.Done
				if !pst.Done {
					pricesState["walk_after_killmail_id"] = pst.After
				}
			}
			sst := st.StatsState()
			statsState := map[string]any{"complete": sst.Done}
			if !sst.Done {
				statsState["backfill_after_killmail_id"] = sst.After
			}
			ist := st.IntelState()
			intelState := map[string]any{"complete": ist.Done}
			if !ist.Done {
				intelState["backfill_day"], intelState["backfill_after_killmail_id"] = ist.Day, ist.After
			}
			mst := st.MonthlyState()
			monthlyState := map[string]any{"complete": mst.Done}
			if !mst.Done {
				monthlyState["backfill_after_killmail_id"] = mst.After
			}
			ast := st.ActivityState()
			activityState := map[string]any{"complete": ast.Done, "geography_loaded": geography.Load() != nil}
			if !ast.Done {
				activityState["backfill_day"], activityState["backfill_after_killmail_id"] = ast.Day, ast.After
			}
			out := map[string]any{"live": liveState, "backfill": backfillState, "history": historyState, "index": indexState, "search_index": searchState, "values": valuesState, "prices": pricesState, "stats": statsState, "intel": intelState, "monthly": monthlyState, "activity": activityState}
			if until := client.BlockedUntil(); !until.IsZero() {
				out["r2z2_blocked_until"] = until.UTC()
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
		if !historyReady() {
			http.Error(w, "not ready: the history import has not finished a pass", http.StatusServiceUnavailable)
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
	errc := make(chan error, 8)
	go func() { errc <- serve(api, apiLn) }()
	go func() { errc <- serve(adminSrv, adminLn) }()

	// The wanderer-kills-compatible API, on its own port: the public route
	// only reaches LISTEN_ADDR.
	var compatSrv *http.Server
	if *compatAddr != "" {
		wm := wk.NewMetrics(reg)
		shaper := &wk.Shaper{Names: resolver}
		hub := &wk.Hub{Store: st, Shaper: shaper, Log: log.With("component", "compat"), Metrics: wm}
		go resolver.RunTickers(base)
		go hub.Run(base)
		compat := &wk.Server{Hub: hub, Store: st, Shaper: shaper, Log: log.With("component", "compat"), Metrics: wm}
		compatSrv = &http.Server{
			Addr:              *compatAddr,
			Handler:           compat.Handler(),
			BaseContext:       func(net.Listener) context.Context { return base },
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       5 * time.Minute,
			MaxHeaderBytes:    64 << 10,
			ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		}
		compatLn, err := net.Listen("tcp", *compatAddr)
		if err != nil {
			return err
		}
		go func() { errc <- serve(compatSrv, compatLn) }()
		log.Info("compatible API listening", "addr", compatLn.Addr().String())
	}
	ready.Store(true)
	log.Info("listening", "addr", apiLn.Addr().String(), "admin", adminLn.Addr().String())

	ingestCtx, stopIngest := context.WithCancel(context.Background())
	defer stopIngest()
	var wg sync.WaitGroup
	if *live {
		l := &ingest.Live{
			Feed: client, Store: st, Log: log.With("component", "live"),
			Start: *liveStart, Metrics: im, IdleWait: *r2z2IdleWait,
		}
		wg.Go(func() {
			if err := l.Run(ingestCtx); err != nil {
				errc <- fmt.Errorf("live feed: %w", err)
			}
		})
	}
	if *live && *backfill {
		b := &ingest.Backfill{Feed: client, Store: st, Log: log.With("component", "backfill"), Metrics: im}
		wg.Go(func() {
			if err := b.Run(ingestCtx); err != nil {
				errc <- fmt.Errorf("backfill: %w", err)
			}
		})
	}
	if *values && *sdeURL != "" {
		if *zkbRate <= 0 || *zkbRate > 5 {
			return fmt.Errorf("zkb-rate %v: want more than 0 and at most 5", *zkbRate)
		}
		before, err := time.Parse("2006-01-02", *fullBefore)
		if err != nil {
			return fmt.Errorf("values-full-history-before: %w", err)
		}
		httpc := &http.Client{Timeout: time.Minute}
		val := &ingest.Valuer{
			Store: st,
			Prices: &zkbprices.Client{
				BaseURL: *zkbURL, HTTP: httpc, UserAgent: *userAgent,
				Limiter: rate.NewLimiter(rate.Limit(*zkbRate), 1), BlockFor: *zkbBlock,
				Observe: im.ObservePrices,
			},
			LoadSDE: func(ctx context.Context) (*zkbvalue.SDE, error) {
				return zkbvalue.LoadSDE(ctx, httpc, *sdeURL, *userAgent)
			},
			Log:               log.With("component", "values"),
			Metrics:           im,
			FullHistoryBefore: before,
		}
		wg.Go(func() {
			if err := val.Run(ingestCtx); err != nil {
				errc <- fmt.Errorf("values: %w", err)
			}
		})
	} else if *values {
		log.Warn("values: SDE_URL is empty, archived killmails keep only their hash")
	}
	valuesOn := *values && *sdeURL != ""
	sf := &ingest.StatsFill{Store: st, Log: log.With("component", "stats"), Metrics: im, Ready: func() bool {
		if !valuesOn {
			return true
		}
		vst, err := st.ValuesState()
		return err == nil && vst.Done
	}}
	wg.Go(func() {
		if err := sf.Run(ingestCtx); err != nil {
			errc <- fmt.Errorf("stats: %w", err)
		}
	})
	mf := &ingest.MonthlyFill{Store: st, Log: log.With("component", "monthly"), Metrics: im, Ready: sf.Ready}
	wg.Go(func() {
		if err := mf.Run(ingestCtx); err != nil {
			errc <- fmt.Errorf("monthly: %w", err)
		}
	})
	if *sdeURL != "" {
		wg.Go(func() {
			loadTypeGroups(ingestCtx, *sdeURL, *userAgent, &typeGroups, log.With("component", "monthly"))
		})
		wg.Go(func() {
			loadGeography(ingestCtx, *sdeURL, *userAgent, &geography, log.With("component", "activity"))
		})
	}
	af := &ingest.ActivityFill{Store: st, Log: log.With("component", "activity"), Metrics: im}
	wg.Go(func() {
		if err := af.Run(ingestCtx); err != nil {
			errc <- fmt.Errorf("activity: %w", err)
		}
	})
	inf := &ingest.IntelFill{Store: st, Log: log.With("component", "intel"), Metrics: im}
	wg.Go(func() {
		if err := inf.Run(ingestCtx); err != nil {
			errc <- fmt.Errorf("intel: %w", err)
		}
	})
	// The index backfills one after the other: they all read every record.
	ix := &ingest.Indexer{Store: st, Log: log.With("component", "index"), Metrics: im}
	sx := &ingest.Indexer{Store: st, Log: log.With("component", "search-index"), Metrics: im, Search: true}
	vx := &ingest.ValueIndexer{Store: st, Log: log.With("component", "value-index"), Metrics: im}
	wg.Go(func() {
		if err := ix.Run(ingestCtx); err != nil {
			errc <- fmt.Errorf("index backfill: %w", err)
			return
		}
		if ingestCtx.Err() != nil {
			return
		}
		if err := sx.Run(ingestCtx); err != nil {
			errc <- fmt.Errorf("search index backfill: %w", err)
			return
		}
		if ingestCtx.Err() != nil {
			return
		}
		if err := vx.Run(ingestCtx); err != nil {
			errc <- fmt.Errorf("value index backfill: %w", err)
		}
	})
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
	if compatSrv != nil {
		// The streams and sockets ended with base; this drains the rest.
		compatSrv.Shutdown(ctx)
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

// loadTypeGroups keeps the ship type groups of /stats/history: loaded from
// eve-sde-server at start, again a minute after a failure, then once a day
// for a new SDE.
func loadTypeGroups(ctx context.Context, sdeURL, userAgent string, into *atomic.Pointer[map[int32]int32], log *slog.Logger) {
	httpc := &http.Client{Timeout: time.Minute}
	for {
		wait := 24 * time.Hour
		m, err := zkbvalue.LoadTypeGroups(ctx, httpc, sdeURL, userAgent)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn("monthly: loading the ship type groups", "err", err, "retry_in", "1m")
			wait = time.Minute
		} else {
			into.Store(&m)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// loadGeography keeps the constellations and regions of the activity
// heatmap: loaded from eve-sde-server at start, again a minute after a
// failure, then once a day for a new SDE.
func loadGeography(ctx context.Context, sdeURL, userAgent string, into *atomic.Pointer[zkbvalue.Geography], log *slog.Logger) {
	httpc := &http.Client{Timeout: time.Minute}
	for {
		wait := 24 * time.Hour
		g, err := zkbvalue.LoadGeography(ctx, httpc, sdeURL, userAgent)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn("activity: loading the constellations and regions", "err", err, "retry_in", "1m")
			wait = time.Minute
		} else {
			into.Store(g)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
