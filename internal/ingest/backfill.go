package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/r2z2"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Backfill reads the files R2Z2 had already published when Live first
// started at the head of the feed: about a week of killmails with
// zKillboard's values, which the archive lacks. It runs once, oldest
// first, behind Live and History in nobody's way but the shared request
// budget, and keeps its own cursor next to Live's. The files it reads go
// into /v1/feed like the others; a killmail Live already stored keeps
// Live's copy.
type Backfill struct {
	Feed  Feed
	Store *store.Store
	Log   *slog.Logger
	// Lookback bounds the search for the oldest file, in sequences.
	Lookback int64
	// MaxBackoff caps the wait after errors.
	MaxBackoff time.Duration
	// Poll is how often Run checks whether Live has set a range yet.
	Poll    time.Duration
	Metrics *Metrics
}

// expiredRun is how many 404s in a row make Backfill look for the oldest
// file again: R2Z2 expires files while a long backfill runs.
const expiredRun = 10

func (b *Backfill) defaults() {
	if b.Lookback <= 0 {
		b.Lookback = defaultLookback
	}
	if b.MaxBackoff <= 0 {
		b.MaxBackoff = 2 * time.Minute
	}
	if b.Poll <= 0 {
		b.Poll = 30 * time.Second
	}
	if b.Log == nil {
		b.Log = slog.Default()
	}
	if b.Metrics == nil {
		b.Metrics = NewMetrics(nil)
	}
}

// Run backfills until the range is done or ctx is done. It returns an
// error only when the store fails.
func (b *Backfill) Run(ctx context.Context) error {
	b.defaults()
	var next, end int64
	for {
		n, e, ok, err := b.Store.Backfill()
		if err != nil {
			return err
		}
		if ok {
			next, end = n, e
			break
		}
		// Live sets the range on its first start; a store that started
		// with another LIVE_START never gets one.
		if _, started, err := b.Store.Cursor(); err != nil {
			return err
		} else if started {
			return nil
		}
		if !sleep(ctx, b.Poll) {
			return nil
		}
	}
	if next >= end && next != 0 {
		return nil
	}
	failures, misses := 0, 0
	for ctx.Err() == nil {
		if next == 0 || misses >= expiredRun {
			lo := max(end-b.Lookback, 0)
			if next > lo {
				lo = next
			}
			oldest, err := findOldest(ctx, b.Feed, lo, end)
			if err != nil {
				failures++
				wait := retryWait(err, failures, 6*time.Second, b.MaxBackoff)
				b.Log.Warn("backfill: looking for the oldest file", "err", err, "retry_in", wait.String())
				sleep(ctx, wait)
				continue
			}
			if next != 0 && oldest > next {
				b.Metrics.liveSkipped.WithLabelValues("expired").Add(float64(oldest - next))
			}
			next, misses = oldest, 0
			if err := b.Store.SetBackfill(next, end); err != nil {
				return err
			}
			b.Log.Info("backfill", "from", next, "to", end-1)
		}
		if next >= end {
			break
		}
		b.Metrics.backfillNext.Set(float64(next))
		e, err := b.Feed.Ephemeral(ctx, next)
		switch {
		case err == nil:
			failures, misses = 0, 0
			km, perr := fromEphemeral(e)
			if perr != nil {
				b.Log.Warn("backfill: invalid killmail, skipped", "sequence", next, "err", perr)
				b.Metrics.liveSkipped.WithLabelValues("invalid").Inc()
				if err := b.Store.SetBackfill(next+1, end); err != nil {
					return err
				}
				next++
				continue
			}
			replaced, err := b.Store.PutBackfill(km, next, e.UploadedAt, next+1, end)
			if err != nil {
				return fmt.Errorf("store: %w", err)
			}
			result := "kept"
			if replaced {
				result = "stored"
			}
			b.Metrics.backfillKillmails.WithLabelValues(result).Inc()
			next++
		case errors.Is(err, r2z2.ErrNotFound):
			// Every sequence here was published: a 404 is a hole, or the
			// file expired. A run of them means the feed expired past us.
			failures = 0
			misses++
			if misses < expiredRun {
				b.Metrics.liveSkipped.WithLabelValues("hole").Inc()
				if err := b.Store.SetBackfill(next+1, end); err != nil {
					return err
				}
				next++
			}
		case ctx.Err() != nil:
		default:
			failures++
			wait := retryWait(err, failures, 6*time.Second, b.MaxBackoff)
			b.Log.Warn("backfill", "sequence", next, "err", err, "retry_in", wait.String())
			sleep(ctx, wait)
		}
	}
	if ctx.Err() == nil {
		b.Metrics.backfillNext.Set(float64(end))
		b.Log.Info("backfill done", "end", end)
	}
	return nil
}
