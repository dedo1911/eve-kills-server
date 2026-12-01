package ingest

import (
	"context"
	"log/slog"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/stats"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// ActivityFill counts for the activity heatmap the killmails of the days it
// keeps that were stored before its keys existed (store.ActivityBackfill),
// in day order and in batches; killmails stored meanwhile are counted as
// they are written. Then, at the first check after midnight UTC, it drops
// the day that fell out.
//
// Like Pilot Intel's, it does not wait for the value pass: the days kept
// are almost all from the live feed, and the few archived killmails among
// them move to their computed values when the pass writes them.
type ActivityFill struct {
	Store   *store.Store
	Log     *slog.Logger
	Batch   int // killmails per batch, 1000 by default
	Metrics *Metrics
	// Every is how often it looks for a day to drop, an hour by default.
	Every time.Duration
}

// Run works until ctx is done. It returns an error only when the store
// fails.
func (f *ActivityFill) Run(ctx context.Context) error {
	if f.Batch <= 0 {
		f.Batch = 1000
	}
	if f.Every <= 0 {
		f.Every = time.Hour
	}
	if f.Log == nil {
		f.Log = slog.Default()
	}
	if f.Metrics == nil {
		f.Metrics = NewMetrics(nil)
	}
	st := f.Store.ActivityState()
	f.observe(st)
	if !st.Done {
		from := stats.ActivityFrom(time.Now())
		var left int64
		for day, n := range f.Store.Counts() {
			if day >= from && day >= st.Day {
				left += n
			}
		}
		f.Metrics.activityTarget.Set(float64(left))
		f.Log.Info("activity: backfill", "from", max(from, st.Day).String(), "killmails", left)
		start, logAt, total := time.Now(), time.Now(), 0
		for ctx.Err() == nil {
			var n int
			var err error
			st, n, err = f.Store.ActivityBackfill(f.Batch)
			if err != nil {
				return err
			}
			total += n
			f.Metrics.activityKillmails.Add(float64(n))
			f.observe(st)
			if st.Done {
				f.Log.Info("activity: backfill done", "killmails", total, "took", time.Since(start).Round(time.Second).String())
				break
			}
			if time.Since(logAt) >= time.Minute {
				logAt = time.Now()
				f.Log.Info("activity: backfill", "day", st.Day.String(), "after", st.After, "killmails", total)
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	var expired killmail.Day
	for {
		now := time.Now()
		if from := stats.ActivityFrom(now); from != expired {
			n, err := f.Store.ActivityExpire(now)
			if err != nil {
				return err
			}
			took := time.Since(now)
			expired = from
			f.Metrics.activityExpired.Add(float64(n))
			f.Metrics.activityExpiry.Set(took.Seconds())
			f.Metrics.activityExpiryAt.SetToCurrentTime()
			f.Log.Info("activity: expired", "before", from.String(), "keys", n, "took", took.Round(time.Millisecond).String())
		}
		if !sleep(ctx, f.Every) {
			return nil
		}
	}
}

func (f *ActivityFill) observe(st store.ActivityState) {
	f.Metrics.activityAfter.Set(float64(st.After))
	if st.Day > 0 {
		f.Metrics.activityDay.Set(float64(st.Day.Time().Unix()))
	}
	if st.Done {
		f.Metrics.activityDone.Set(1)
	}
}
