package ingest

import (
	"context"
	"log/slog"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/stats"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// StatsFill counts the killmails stored before the statistics existed
// (store.StatsBackfill), in ID order and in batches, once Ready says so:
// after the value pass, so archived killmails are counted with their
// values rather than at zero and corrected later. Killmails stored
// meanwhile are counted as they are written. Then, once a day, it drops the
// recent days past stats.RecentDays.
type StatsFill struct {
	Store   *store.Store
	Log     *slog.Logger
	Batch   int // killmails per batch, 2000 by default
	Metrics *Metrics
	// Ready, when set, holds the backfill until it returns true.
	Ready func() bool
}

// Run works until ctx is done. It returns an error only when the store
// fails.
func (f *StatsFill) Run(ctx context.Context) error {
	if f.Batch <= 0 {
		f.Batch = 2000
	}
	if f.Log == nil {
		f.Log = slog.Default()
	}
	if f.Metrics == nil {
		f.Metrics = NewMetrics(nil)
	}
	st := f.Store.StatsState()
	f.Metrics.statsAfter.Set(float64(st.After))
	if !st.Done {
		logged := false
		for f.Ready != nil && !f.Ready() {
			if !logged {
				f.Log.Info("stats: backfill waits for the value pass")
				logged = true
			}
			if !sleep(ctx, time.Minute) {
				return nil
			}
		}
		last, err := f.Store.LastID()
		if err != nil {
			return err
		}
		f.Metrics.statsTarget.Set(float64(last))
		f.Log.Info("stats: backfill", "after", st.After, "last_killmail_id", last)
		start, logAt, total := time.Now(), time.Now(), 0
		for ctx.Err() == nil {
			st, n, err := f.Store.StatsBackfill(f.Batch)
			if err != nil {
				return err
			}
			total += n
			f.Metrics.statsKillmails.Add(float64(n))
			f.Metrics.statsAfter.Set(float64(st.After))
			if st.Done {
				f.Log.Info("stats: backfill done", "killmails", total, "took", time.Since(start).Round(time.Second).String())
				break
			}
			if time.Since(logAt) >= time.Minute {
				logAt = time.Now()
				f.Log.Info("stats: backfill", "after", st.After, "last_killmail_id", last, "killmails", total)
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	f.Metrics.statsDone.Set(1)
	for {
		if err := f.Store.PruneRecent(stats.RecentFrom(time.Now())); err != nil {
			return err
		}
		if !sleep(ctx, 24*time.Hour) {
			return nil
		}
	}
}
