// Package ingest fills the store from R2Z2: Live follows the feed of new
// killmails, History imports the daily archives and fills what the feed
// missed.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/r2z2"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Feed is the part of the R2Z2 client Live uses.
type Feed interface {
	Sequence(ctx context.Context) (int64, error)
	Ephemeral(ctx context.Context, seq int64) (*r2z2.Ephemeral, error)
}

// Live follows the R2Z2 feed. The next sequence to fetch is stored with
// every killmail, in the same batch, so after a crash, a restart or an
// outage of zKillboard it resumes where it stopped. Files stay on R2Z2 for
// at least 24 hours (a week, in practice); a longer gap is skipped, and
// History brings those killmails in from the archive, without zKillboard's
// values.
type Live struct {
	Feed  Feed
	Store *store.Store
	Log   *slog.Logger
	// Interval is the least time between two requests. It sets the
	// catch-up speed; zKillboard allows 15 a second per IP, shared with
	// everything else in the cluster that reads R2Z2.
	Interval time.Duration
	// IdleWait is the wait after a 404 at the head of the feed. zKillboard
	// asks for at least six seconds.
	IdleWait time.Duration
	// MaxBackoff caps the wait after errors.
	MaxBackoff time.Duration
	// Start is where a store without a cursor starts: "oldest" (the oldest
	// file R2Z2 still has, to get zKillboard's values for the last days),
	// "latest" or a sequence number.
	Start string
	// Lookback bounds the search for the oldest file, in sequences.
	Lookback int64
	Metrics  *Metrics

	last time.Time
	// misses counts consecutive 404s on the same sequence below the
	// pointer.
	misses int
}

// holeProbe is how many sequences past a missing one are tried before
// deciding the feed expired past the cursor.
const holeProbe = 10

// maxPayloadErrors is how many times a file that is not a valid killmail
// is fetched again before it is skipped.
const maxPayloadErrors = 3

func (l *Live) defaults() {
	if l.Interval <= 0 {
		l.Interval = 250 * time.Millisecond
	}
	if l.IdleWait <= 0 {
		l.IdleWait = 6 * time.Second
	}
	if l.MaxBackoff <= 0 {
		l.MaxBackoff = 2 * time.Minute
	}
	if l.Lookback <= 0 {
		l.Lookback = 3_000_000
	}
	if l.Log == nil {
		l.Log = slog.Default()
	}
	if l.Metrics == nil {
		l.Metrics = NewMetrics(nil)
	}
}

// Run follows the feed until ctx is done. It returns an error only when
// the store fails.
func (l *Live) Run(ctx context.Context) error {
	l.defaults()
	next, err := l.start(ctx)
	if err != nil {
		return err
	}
	l.Log.Info("live feed", "next_sequence", next)
	failures, payloadErrors := 0, 0
	for ctx.Err() == nil {
		l.Metrics.liveNext.Set(float64(next))
		if !l.pace(ctx) {
			break
		}
		e, err := l.Feed.Ephemeral(ctx, next)
		switch {
		case err == nil:
			failures = 0
			l.misses = 0
			stored, err := l.save(e, next)
			if err != nil {
				return err
			}
			if !stored {
				payloadErrors++
				if payloadErrors < maxPayloadErrors {
					continue
				}
				l.Log.Error("skipping a sequence that is not a valid killmail", "sequence", next)
				l.Metrics.liveSkipped.WithLabelValues("invalid").Inc()
				if err := l.Store.SetCursor(next + 1); err != nil {
					return err
				}
			}
			payloadErrors = 0
			next++
		case errors.Is(err, r2z2.ErrNotFound):
			failures = 0
			n, wait, err := l.notFound(ctx, next)
			if err != nil {
				return err
			}
			next = n
			sleep(ctx, wait)
		case ctx.Err() != nil:
		default:
			failures++
			wait := backoff(failures, l.IdleWait, l.MaxBackoff)
			var se *r2z2.StatusError
			if errors.As(err, &se) && se.RetryAfter > wait {
				wait = se.RetryAfter
			}
			l.Log.Warn("live feed", "sequence", next, "err", err, "retry_in", wait.String())
			sleep(ctx, wait)
		}
	}
	return nil
}

// save stores one file of the feed. stored is false when the file is not a
// valid killmail; err is set only when the store fails.
func (l *Live) save(e *r2z2.Ephemeral, seq int64) (stored bool, err error) {
	info, err := killmail.Inspect(e.ESI)
	if err == nil && e.KillmailID != info.ID {
		err = fmt.Errorf("killmail_id %d, esi.killmail_id %d", e.KillmailID, info.ID)
	}
	var rec []byte
	if err == nil {
		zkb := []byte(e.ZKB)
		if len(zkb) == 0 || string(zkb) == "null" {
			zkb = killmail.HashZKB(e.Hash)
		}
		rec, err = killmail.Build(e.ESI, zkb)
	}
	if err != nil {
		l.Log.Warn("invalid killmail in the live feed", "sequence", seq, "err", err)
		return false, nil
	}
	if e.SequenceID != 0 && e.SequenceID != seq {
		l.Log.Warn("sequence_id differs from the file name", "sequence", seq, "sequence_id", e.SequenceID)
	}
	inserted, err := l.Store.PutLive(store.Killmail{ID: info.ID, Day: info.Day, Record: rec}, seq, e.UploadedAt, seq+1)
	if err != nil {
		return false, fmt.Errorf("store: %w", err)
	}
	result := "updated"
	if inserted {
		result = "new"
	}
	l.Metrics.liveKillmails.WithLabelValues(result).Inc()
	if e.UploadedAt > 0 {
		l.Metrics.liveUploaded.Set(float64(e.UploadedAt))
	}
	l.Log.Debug("killmail", "sequence", seq, "killmail_id", info.ID, "result", result)
	return true, nil
}

// notFound decides what a 404 on next means. Past the pointer it is the
// head of the feed: wait and ask again. At or below it the file should
// exist: after a second 404 the sequence is a hole (the next ones exist)
// or the feed expired past it (they don't), and the cursor moves on.
func (l *Live) notFound(ctx context.Context, next int64) (int64, time.Duration, error) {
	head, err := l.Feed.Sequence(ctx)
	if err != nil {
		l.Log.Warn("live feed: sequence.json", "err", err)
		return next, l.IdleWait, nil
	}
	l.Metrics.livePointer.Set(float64(head))
	if next > head {
		l.misses = 0
		return next, l.IdleWait, nil
	}
	l.misses++
	if l.misses < 2 {
		return next, l.IdleWait, nil
	}
	l.misses = 0
	for i := int64(1); i <= holeProbe; i++ {
		if !l.pace(ctx) {
			return next, 0, nil
		}
		_, err := l.Feed.Ephemeral(ctx, next+i)
		if err == nil {
			l.Log.Warn("skipping missing sequences", "from", next, "to", next+i-1)
			l.Metrics.liveSkipped.WithLabelValues("hole").Add(float64(i))
			return next + i, 0, l.Store.SetCursor(next + i)
		}
		if !errors.Is(err, r2z2.ErrNotFound) {
			return next, l.IdleWait, nil
		}
	}
	oldest, err := l.oldest(ctx, next+holeProbe, head)
	if err != nil {
		l.Log.Warn("live feed: looking for the oldest file", "err", err)
		return next, l.IdleWait, nil
	}
	l.Log.Warn("the live feed expired past the cursor: the history import brings those killmails in without zKillboard's values",
		"from", next, "to", oldest-1)
	l.Metrics.liveSkipped.WithLabelValues("expired").Add(float64(oldest - next))
	return oldest, 0, l.Store.SetCursor(oldest)
}

// start returns the stored cursor, or picks and stores the first sequence.
func (l *Live) start(ctx context.Context) (int64, error) {
	next, ok, err := l.Store.Cursor()
	if err != nil {
		return 0, err
	}
	if ok {
		return next, nil
	}
	for failures := 1; ctx.Err() == nil; failures++ {
		next, err = l.initial(ctx)
		if err == nil {
			l.Log.Info("live feed: first start", "start", l.Start, "sequence", next)
			return next, l.Store.SetCursor(next)
		}
		wait := backoff(failures, l.IdleWait, l.MaxBackoff)
		l.Log.Warn("live feed: finding the first sequence", "err", err, "retry_in", wait.String())
		sleep(ctx, wait)
	}
	return 0, ctx.Err()
}

func (l *Live) initial(ctx context.Context) (int64, error) {
	switch l.Start {
	case "", "oldest", "latest":
	default:
		n, err := strconv.ParseInt(l.Start, 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("start %q: want oldest, latest or a sequence", l.Start)
		}
		return n, nil
	}
	head, err := l.Feed.Sequence(ctx)
	if err != nil {
		return 0, err
	}
	if l.Start == "latest" {
		return head, nil
	}
	return l.oldest(ctx, max(head-l.Lookback, 0), head)
}

// oldest finds the oldest file R2Z2 still has between lo (assumed gone)
// and hi (assumed present) with a binary search: about 20 requests.
func (l *Live) oldest(ctx context.Context, lo, hi int64) (int64, error) {
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if !l.pace(ctx) {
			return 0, ctx.Err()
		}
		_, err := l.Feed.Ephemeral(ctx, mid)
		switch {
		case err == nil:
			hi = mid
		case errors.Is(err, r2z2.ErrNotFound):
			lo = mid
		default:
			return 0, err
		}
	}
	return hi, nil
}

// pace waits until Interval has passed since the previous request. It
// returns false when ctx is done.
func (l *Live) pace(ctx context.Context) bool {
	if wait := time.Until(l.last.Add(l.Interval)); wait > 0 {
		if !sleep(ctx, wait) {
			return false
		}
	}
	l.last = time.Now()
	return ctx.Err() == nil
}

// sleep waits d or until ctx is done, reporting whether the wait ended
// normally.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// backoff doubles from base at every failure, up to limit.
func backoff(failures int, base, limit time.Duration) time.Duration {
	d := base
	for i := 1; i < failures && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}
