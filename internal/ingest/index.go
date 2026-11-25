package ingest

import (
	"context"
	"log/slog"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Indexer puts the killmails stored before the participant index existed
// into it (store.IndexBackfill), in ID order and in batches. It reads only
// the database: it costs CPU and disk, no R2Z2 request. Killmails stored
// while it runs are indexed by the write that stores them. Once done, it
// does nothing at the next start.
type Indexer struct {
	Store   *store.Store
	Log     *slog.Logger
	Batch   int // killmails per batch, 2000 by default
	Metrics *Metrics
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
	st, err := x.Store.IndexState()
	if err != nil {
		return err
	}
	x.Metrics.indexAfter.Set(float64(st.After))
	if st.Done {
		x.Metrics.indexDone.Set(1)
		return nil
	}
	last, err := x.Store.LastID()
	if err != nil {
		return err
	}
	x.Metrics.indexTarget.Set(float64(last))
	x.Log.Info("index backfill", "after", st.After, "last_killmail_id", last)
	start, logged, total := time.Now(), time.Now(), 0
	for ctx.Err() == nil {
		st, n, err := x.Store.IndexBackfill(x.Batch)
		if err != nil {
			return err
		}
		total += n
		x.Metrics.indexKillmails.Add(float64(n))
		x.Metrics.indexAfter.Set(float64(st.After))
		if st.Done {
			x.Metrics.indexDone.Set(1)
			x.Log.Info("index backfill done", "killmails", total, "took", time.Since(start).Round(time.Second).String())
			return nil
		}
		if time.Since(logged) >= time.Minute {
			logged = time.Now()
			x.Log.Info("index backfill", "after", st.After, "last_killmail_id", last, "killmails", total)
		}
	}
	return nil
}
