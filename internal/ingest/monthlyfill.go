package ingest

import (
	"context"
	"log/slog"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// MonthlyFill counts in the monthly statistics the killmails stored before
// they existed (store.MonthlyBackfill), in ID order and in batches, once
// Ready says so: after the value pass, like the totals, so archived
// killmails are counted with their points and ISK rather than at zero and
// corrected later. Killmails stored meanwhile are counted as they are
// written. Nothing expires: the months are kept for good.
type MonthlyFill struct {
	Store   *store.Store
	Log     *slog.Logger
	Batch   int // killmails per batch, 2000 by default
	Metrics *Metrics
	// Ready, when set, holds the backfill until it returns true.
	Ready func() bool
}

// Run works until the backfill is done or ctx is. It returns an error only
// when the store fails.
func (f *MonthlyFill) Run(ctx context.Context) error {
	if f.Batch <= 0 {
		f.Batch = 2000
	}
	if f.Log == nil {
		f.Log = slog.Default()
	}
	if f.Metrics == nil {
		f.Metrics = NewMetrics(nil)
	}
	st := f.Store.MonthlyState()
	f.Metrics.monthlyAfter.Set(float64(st.After))
	if st.Done {
		f.Metrics.monthlyDone.Set(1)
		return nil
	}
	logged := false
	for f.Ready != nil && !f.Ready() {
		if !logged {
			f.Log.Info("monthly: backfill waits for the value pass")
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
	f.Metrics.monthlyTarget.Set(float64(last))
	f.Log.Info("monthly: backfill", "after", st.After, "last_killmail_id", last)
	start, logAt, total := time.Now(), time.Now(), 0
	for ctx.Err() == nil {
		var n int
		st, n, err = f.Store.MonthlyBackfill(f.Batch)
		if err != nil {
			return err
		}
		total += n
		f.Metrics.monthlyKillmails.Add(float64(n))
		f.Metrics.monthlyAfter.Set(float64(st.After))
		if st.Done {
			f.Metrics.monthlyDone.Set(1)
			f.Log.Info("monthly: backfill done", "killmails", total, "took", time.Since(start).Round(time.Second).String())
			return nil
		}
		if time.Since(logAt) >= time.Minute {
			logAt = time.Now()
			f.Log.Info("monthly: backfill", "after", st.After, "last_killmail_id", last, "killmails", total)
		}
	}
	return nil
}
