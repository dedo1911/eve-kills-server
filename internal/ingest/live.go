// Package ingest fills the store from R2Z2: Live follows the feed of new
// killmails, Backfill reads the part of the feed published before the
// first start, History imports the daily archives and fills what the feed
// missed.
//
// None of them paces its requests: the R2Z2 client's limiter holds every
// request of the process to one budget (see r2z2.Client.Limiter).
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

// Feed is the part of the R2Z2 client Live and Backfill use.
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
	// IdleWait is the wait after a 404 at the head of the feed. zKillboard
	// asks for at least six seconds, and R2Z2 bans an IP for an hour over
	// "excessive 404 responses": processes behind one IP each wait six
	// seconds times their number. Default six seconds.
	IdleWait time.Duration
	// HoleWait is how long a sequence keeps answering 404 at the head
	// before the loop looks one file further for a hole, and the time
	// between two looks. Default one minute.
	HoleWait time.Duration
	// MaxBackoff caps the wait after errors.
	MaxBackoff time.Duration
	// Start is where a store without a cursor starts: "latest" (the head of
	// the feed, recording the files already published for Backfill),
	// "oldest" (the oldest file R2Z2 still has) or a sequence number.
	Start string
	// Lookback bounds the search for the oldest file, in sequences.
	Lookback int64
	Metrics  *Metrics

	// misses counts consecutive 404s on the same sequence below the
	// pointer.
	misses int
	// head is the pointer sequence.json gave, read once after a start;
	// headRead says it was, headAt when a failed read was tried.
	head     int64
	headRead bool
	headAt   time.Time
	// missedSeq has answered 404 since missedAt (zero after a hit). probe
	// is how far past it the loop last looked for a hole, at probedAt.
	missedSeq int64
	missedAt  time.Time
	probe     int64
	probedAt  time.Time
}

// holeProbe is how many sequences past a missing one are tried before
// deciding the feed expired past the cursor.
const holeProbe = 10

// maxPayloadErrors is how many times a file that is not a valid killmail
// is fetched again before it is skipped.
const maxPayloadErrors = 3

// defaultLookback bounds the search for the oldest file: R2Z2 keeps about
// 100,000 a week.
const defaultLookback = 3_000_000

func (l *Live) defaults() {
	if l.IdleWait <= 0 {
		l.IdleWait = 6 * time.Second
	}
	if l.HoleWait <= 0 {
		l.HoleWait = time.Minute
	}
	if l.MaxBackoff <= 0 {
		l.MaxBackoff = 2 * time.Minute
	}
	if l.Lookback <= 0 {
		l.Lookback = defaultLookback
	}
	if l.Start == "" {
		l.Start = "latest"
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
	// sequence.json is read once per start (see notFound).
	l.headRead, l.headAt, l.missedAt, l.probedAt = false, time.Time{}, time.Time{}, time.Time{}
	// The live feed's requests go before the backfill's and the history
	// import's (see r2z2.Urgent).
	ctx = r2z2.Urgent(ctx)
	next, err := l.start(ctx)
	if err != nil {
		return err
	}
	l.Log.Info("live feed", "next_sequence", next)
	failures, payloadErrors := 0, 0
	for ctx.Err() == nil {
		l.Metrics.liveNext.Set(float64(next))
		e, err := l.Feed.Ephemeral(ctx, next)
		switch {
		case err == nil:
			failures = 0
			l.misses = 0
			l.missedAt = time.Time{}
			km, perr := fromEphemeral(e)
			if perr != nil {
				payloadErrors++
				l.Log.Warn("invalid killmail in the live feed", "sequence", next, "err", perr)
				if payloadErrors < maxPayloadErrors {
					continue
				}
				l.Log.Error("skipping a sequence that is not a valid killmail", "sequence", next)
				l.Metrics.liveSkipped.WithLabelValues("invalid").Inc()
				if err := l.Store.SetCursor(next + 1); err != nil {
					return err
				}
				payloadErrors = 0
				next++
				continue
			}
			payloadErrors = 0
			inserted, err := l.Store.PutLive(km, next, e.UploadedAt, next+1)
			if err != nil {
				return fmt.Errorf("store: %w", err)
			}
			result := "updated"
			if inserted {
				result = "new"
			}
			l.Metrics.liveKillmails.WithLabelValues(result).Inc()
			if e.UploadedAt > 0 {
				l.Metrics.liveUploaded.Set(float64(e.UploadedAt))
			}
			l.Log.Debug("killmail", "sequence", next, "killmail_id", km.ID, "result", result)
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
			wait := retryWait(err, failures, l.IdleWait, l.MaxBackoff)
			l.Log.Warn("live feed", "sequence", next, "err", err, "retry_in", wait.String())
			sleep(ctx, wait)
		}
	}
	return nil
}

// fromEphemeral checks a file of the feed and builds its record.
func fromEphemeral(e *r2z2.Ephemeral) (store.Killmail, error) {
	info, err := killmail.Inspect(e.ESI)
	if err != nil {
		return store.Killmail{}, err
	}
	if e.KillmailID != info.ID {
		return store.Killmail{}, fmt.Errorf("killmail_id %d, esi.killmail_id %d", e.KillmailID, info.ID)
	}
	zkb := []byte(e.ZKB)
	if len(zkb) == 0 || string(zkb) == "null" {
		zkb = killmail.HashZKB(e.Hash)
	}
	rec, err := killmail.Build(e.ESI, zkb)
	if err != nil {
		return store.Killmail{}, err
	}
	return store.Killmail{ID: info.ID, Day: info.Day, Record: rec}, nil
}

// notFound decides what a 404 on next means.
//
// zKillboard wants sequence.json read only at startup (Squizz,
// 2026-12-02): we read it after every 404 and the IP got banned. So the
// first 404 after a start reads the pointer, once. At or below it the file
// should exist: after a second 404 the sequence is a hole (the next ones
// exist) or the feed expired past it during a downtime (they don't), and
// the cursor moves on.
//
// Past the pointer it is the head of the feed: wait and ask again. A hole
// at the head looks the same, except that it never fills, so once next has
// been missing for HoleWait the loop looks one file further, then two, up
// to holeProbe, one look per HoleWait. A file found there means next was
// skipped; the loop then takes the first file from next on that exists.
func (l *Live) notFound(ctx context.Context, next int64) (int64, time.Duration, error) {
	now := time.Now()
	if l.missedAt.IsZero() || l.missedSeq != next {
		l.missedSeq, l.missedAt, l.probe = next, now, 0
	}
	if !l.headRead && (l.headAt.IsZero() || now.Sub(l.headAt) >= l.HoleWait) {
		l.headAt = now
		head, err := l.Feed.Sequence(ctx)
		if err != nil {
			l.Log.Warn("live feed: sequence.json", "err", err)
			return next, l.IdleWait, nil
		}
		l.headRead, l.head = true, head
		l.Metrics.livePointer.Set(float64(head))
	}
	if next > l.head {
		l.misses = 0
		return l.holeAtHead(ctx, next, now)
	}
	l.misses++
	if l.misses < 2 {
		return next, l.IdleWait, nil
	}
	l.misses = 0
	for i := int64(1); i <= holeProbe; i++ {
		_, err := l.Feed.Ephemeral(ctx, next+i)
		if err == nil {
			return l.skipHole(next, next+i)
		}
		if !errors.Is(err, r2z2.ErrNotFound) {
			return next, l.IdleWait, nil
		}
	}
	oldest, err := findOldest(ctx, l.Feed, next+holeProbe, l.head)
	if err != nil {
		l.Log.Warn("live feed: looking for the oldest file", "err", err)
		return next, l.IdleWait, nil
	}
	l.Log.Warn("the live feed expired past the cursor: the history import brings those killmails in without zKillboard's values",
		"from", next, "to", oldest-1)
	l.Metrics.liveSkipped.WithLabelValues("expired").Add(float64(oldest - next))
	return oldest, 0, l.Store.SetCursor(oldest)
}

// holeAtHead looks past next, which has been missing past the pointer,
// for a file published after it (see notFound).
func (l *Live) holeAtHead(ctx context.Context, next int64, now time.Time) (int64, time.Duration, error) {
	if now.Sub(l.missedAt) < l.HoleWait || now.Sub(l.probedAt) < l.HoleWait {
		return next, l.IdleWait, nil
	}
	l.probedAt = now
	l.probe = min(l.probe+1, holeProbe)
	if _, err := l.Feed.Ephemeral(ctx, next+l.probe); err != nil {
		// Still the head (or a failure the next 404 will retry).
		return next, l.IdleWait, nil
	}
	// next+probe exists. Files are numbered in order but may land out of
	// order, so next itself is asked again before anything is skipped.
	for i := int64(0); i < l.probe; i++ {
		_, err := l.Feed.Ephemeral(ctx, next+i)
		if err == nil {
			return l.skipHole(next, next+i)
		}
		if !errors.Is(err, r2z2.ErrNotFound) {
			return next, l.IdleWait, nil
		}
	}
	return l.skipHole(next, next+l.probe)
}

// skipHole moves the cursor from next to to, the first file that exists.
func (l *Live) skipHole(next, to int64) (int64, time.Duration, error) {
	if to == next {
		return next, 0, nil
	}
	l.Log.Warn("skipping missing sequences", "from", next, "to", to-1)
	l.Metrics.liveSkipped.WithLabelValues("hole").Add(float64(to - next))
	return to, 0, l.Store.SetCursor(to)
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
			if l.Start == "latest" {
				// Backfill reads what R2Z2 already published, oldest first.
				if err := l.Store.SetBackfill(0, next); err != nil {
					return 0, err
				}
			}
			return next, l.Store.SetCursor(next)
		}
		wait := retryWait(err, failures, l.IdleWait, l.MaxBackoff)
		l.Log.Warn("live feed: finding the first sequence", "err", err, "retry_in", wait.String())
		sleep(ctx, wait)
	}
	return 0, ctx.Err()
}

func (l *Live) initial(ctx context.Context) (int64, error) {
	switch l.Start {
	case "oldest", "latest":
	default:
		n, err := strconv.ParseInt(l.Start, 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("start %q: want latest, oldest or a sequence", l.Start)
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
	return findOldest(ctx, l.Feed, max(head-l.Lookback, 0), head)
}

// findOldest finds the oldest file R2Z2 still has between lo (assumed
// gone) and hi (assumed present) with a binary search: about 20 requests.
func findOldest(ctx context.Context, feed Feed, lo, hi int64) (int64, error) {
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		_, err := feed.Ephemeral(ctx, mid)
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

// retryWait is the wait after a failed request: the backoff, or longer
// when R2Z2 asked for it.
func retryWait(err error, failures int, base, limit time.Duration) time.Duration {
	wait := backoff(failures, base, limit)
	var se *r2z2.StatusError
	if errors.As(err, &se) && se.RetryAfter > wait {
		wait = se.RetryAfter
	}
	return wait
}
