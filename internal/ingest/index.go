package ingest

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Indexer puts the killmails stored before the participant index existed
// into it (store.IndexBackfill), or with Search set those stored before
// the search index existed into that one (store.SearchIndexBackfill), in
// ID order and in batches. It reads only the database: it costs CPU and
// disk, no R2Z2 request. Killmails stored while it runs are indexed by the
// write that stores them. Once done, it does nothing at the next start.
type Indexer struct {
	Store   *store.Store
	Log     *slog.Logger
	Batch   int // killmails per batch, 2000 by default
	Metrics *Metrics
	// Search walks the search index (systems and ship types) instead of
	// the participant index.
	Search bool
}

// Run indexes until no killmail is left or ctx is done. It returns an
// error only when the store fails.
func (x *Indexer) Run(ctx context.Context) error {
	if x.Batch <= 0 {
		x.Batch = 2000
	}
	if x.Log == nil {
		x.Log = slog.Default()
	}
	if x.Metrics == nil {
		x.Metrics = NewMetrics(nil)
	}
	name, state, backfill := "index backfill", x.Store.IndexState, x.Store.IndexBackfill
	done, after, target, killmails := x.Metrics.indexDone, x.Metrics.indexAfter, x.Metrics.indexTarget, x.Metrics.indexKillmails
	if x.Search {
		name, state, backfill = "search index backfill", x.Store.SearchIndexState, x.Store.SearchIndexBackfill
		done, after, target, killmails = x.Metrics.searchDone, x.Metrics.searchAfter, x.Metrics.searchTarget, x.Metrics.searchKillmails
	}
	return runIndexer(ctx, x, name, state, backfill, done, after, target, killmails)
}

func runIndexer(ctx context.Context, x *Indexer, name string, state func() (store.IndexState, error),
	backfill func(int) (store.IndexState, int, error), done, after, target prometheus.Gauge, killmails prometheus.Counter) error {
	st, err := state()
	if err != nil {
		return err
	}
	after.Set(float64(st.After))
	if st.Done {
		done.Set(1)
		return nil
	}
	last, err := x.Store.LastID()
	if err != nil {
		return err
	}
	target.Set(float64(last))
	x.Log.Info(name, "after", st.After, "last_killmail_id", last)
	start, logged, total := time.Now(), time.Now(), 0
	for ctx.Err() == nil {
		st, n, err := backfill(x.Batch)
		if err != nil {
			return err
		}
		total += n
		killmails.Add(float64(n))
		after.Set(float64(st.After))
		if st.Done {
			done.Set(1)
			x.Log.Info(name+" done", "killmails", total, "took", time.Since(start).Round(time.Second).String())
			return nil
		}
		if time.Since(logged) >= time.Minute {
			logged = time.Now()
			x.Log.Info(name, "after", st.After, "last_killmail_id", last, "killmails", total)
		}
	}
	return nil
}
