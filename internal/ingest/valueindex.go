package ingest

import (
	"context"
	"log/slog"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// ValueIndexer puts the killmails stored before the value index existed
// into it (store.ValueIndexBackfill), newest day first and in batches, so
// that the windows a search by value asks most, the last days, are read
// from the index within minutes of the start. Killmails stored meanwhile
// get their entries from the write that stores them. It reads only the
// database. Once done, it does nothing at the next start.
type ValueIndexer struct {
	Store   *store.Store
	Log     *slog.Logger
	Batch   int // killmails per batch, 1000 by default
	Metrics *Metrics
}

// Run indexes until no killmail is left or ctx is done. It returns an
// error only when the store fails.
func (x *ValueIndexer) Run(ctx context.Context) error {
	if x.Batch <= 0 {
		x.Batch = 1000
	}
	if x.Log == nil {
		x.Log = slog.Default()
	}
	if x.Metrics == nil {
		x.Metrics = NewMetrics(nil)
	}
	st := x.Store.ValueIndexState()
	x.observe(st)
	if st.Done {
		return nil
	}
	var left int64
	for day, n := range x.Store.Counts() {
		if st.Day == 0 || day <= st.Day {
			left += n
		}
	}
	x.Metrics.valueIndexTarget.Set(float64(left))
	x.Log.Info("value index backfill", "day", st.Day.String(), "killmails", left)
	start, logged, total := time.Now(), time.Now(), 0
	for ctx.Err() == nil {
		var n int
		var err error
		st, n, err = x.Store.ValueIndexBackfill(x.Batch)
		if err != nil {
			return err
		}
		total += n
		x.Metrics.valueIndexKillmails.Add(float64(n))
		x.observe(st)
		if st.Done {
			x.Log.Info("value index backfill done", "killmails", total, "took", time.Since(start).Round(time.Second).String())
			return nil
		}
		if time.Since(logged) >= time.Minute {
			logged = time.Now()
			x.Log.Info("value index backfill", "day", st.Day.String(), "killmails", total)
		}
	}
	return nil
}

func (x *ValueIndexer) observe(st store.ValueIndexState) {
	if st.Day > 0 {
		x.Metrics.valueIndexDay.Set(float64(st.Day.Time().Unix()))
	}
	if st.Done {
		x.Metrics.valueIndexDone.Set(1)
	}
}
