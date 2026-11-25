package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/r2z2"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Archive is the part of the R2Z2 client History uses.
type Archive interface {
	Totals(ctx context.Context) (map[killmail.Day]int, error)
	Hashes(ctx context.Context, day killmail.Day) (map[int64]string, error)
	Raw(ctx context.Context, day killmail.Day, fn func(id int64, esi json.RawMessage) error) error
}

// History imports R2Z2's daily archives. Every pass reads totals.json and
// imports each day whose count differs from the one recorded when the day
// was last imported, newest first: on the first start that is every day
// since 2007, later the day just closed and the old days zKillboard
// received late killmails for. A day is imported whole or recorded not at
// all, so an interrupted import is redone on the next pass, skipping the
// killmails already stored.
//
// The archive has the ESI killmail and its hash, not zKillboard's values
// and labels: a killmail first seen here gets zkb {"hash": ...}, and one
// the live feed already stored keeps its copy.
type History struct {
	Archive Archive
	Store   *store.Store
	Log     *slog.Logger
	// Interval is the time between two passes once nothing is left to
	// import. R2Z2 publishes a day around 06:30 UTC the day after.
	Interval time.Duration
	// Pause is the wait between two days of an import.
	Pause time.Duration
	// MaxBackoff caps the wait after errors.
	MaxBackoff time.Duration
	Metrics    *Metrics
	Now        func() time.Time
}

// historyBatch is how many killmails go into one write.
const historyBatch = 2000

func (h *History) defaults() {
	if h.Interval <= 0 {
		h.Interval = time.Hour
	}
	if h.Pause < 0 {
		h.Pause = 0
	}
	if h.MaxBackoff <= 0 {
		h.MaxBackoff = 30 * time.Minute
	}
	if h.Log == nil {
		h.Log = slog.Default()
	}
	if h.Metrics == nil {
		h.Metrics = NewMetrics(nil)
	}
	if h.Now == nil {
		h.Now = time.Now
	}
}

// Run imports until ctx is done. It returns an error only when the store
// fails.
func (h *History) Run(ctx context.Context) error {
	h.defaults()
	failures := 0
	for ctx.Err() == nil {
		err := h.Sync(ctx)
		var se storeError
		switch {
		case errors.As(err, &se):
			return se.err
		case err != nil && ctx.Err() == nil:
			failures++
			wait := backoff(failures, time.Minute, h.MaxBackoff)
			h.Log.Warn("history import", "err", err, "retry_in", wait.String())
			sleep(ctx, wait)
		default:
			failures = 0
			sleep(ctx, h.Interval)
		}
	}
	return nil
}

type storeError struct{ err error }

func (e storeError) Error() string { return "store: " + e.err.Error() }

// Sync makes one pass: it imports every day whose count changed. It stops
// at the first failed day, which is tried again on the next pass.
func (h *History) Sync(ctx context.Context) error {
	h.defaults()
	totals, err := h.Archive.Totals(ctx)
	if err != nil {
		return err
	}
	states, err := h.Store.DayStates()
	if err != nil {
		return storeError{err}
	}
	h.coverage(totals, states)
	// Today's archive is not complete until tomorrow.
	today := killmail.DayOf(h.Now())
	var pending []killmail.Day
	for day, total := range totals {
		if day >= today {
			continue
		}
		if st, ok := states[day]; !ok || st.ZkillTotal != total {
			pending = append(pending, day)
		}
	}
	slices.Sort(pending)
	slices.Reverse(pending)
	h.Metrics.historyPending.Set(float64(len(pending)))
	if len(pending) > 0 {
		h.Log.Info("history import", "days", len(pending), "newest", pending[0], "oldest", pending[len(pending)-1])
	}
	for i, day := range pending {
		if i > 0 && !sleep(ctx, h.Pause) {
			return ctx.Err()
		}
		if err := h.importDay(ctx, day, totals[day]); err != nil {
			h.Metrics.historyDays.WithLabelValues("failed").Inc()
			return err
		}
		h.Metrics.historyPending.Set(float64(len(pending) - i - 1))
		states[day] = store.DayState{ZkillTotal: totals[day]}
		h.coverage(totals, states)
	}
	now := h.Now()
	if err := h.Store.SetHistorySynced(now); err != nil {
		return storeError{err}
	}
	h.Metrics.historyLastSync.Set(float64(now.Unix()))
	return nil
}

func (h *History) importDay(ctx context.Context, day killmail.Day, total int) error {
	start := time.Now()
	hashes, err := h.Archive.Hashes(ctx, day)
	if err != nil && !errors.Is(err, r2z2.ErrNotFound) {
		return err
	}
	st := store.DayState{ZkillTotal: total}
	batch := make([]store.Killmail, 0, historyBatch)
	flush := func() error {
		n, err := h.Store.PutHistory(batch)
		if err != nil {
			return storeError{err}
		}
		st.Inserted += n
		h.Metrics.historyKillmails.WithLabelValues("new").Add(float64(n))
		h.Metrics.historyKillmails.WithLabelValues("known").Add(float64(len(batch) - n))
		batch = batch[:0]
		return nil
	}
	invalid, noHash := 0, 0
	err = h.Archive.Raw(ctx, day, func(id int64, esi json.RawMessage) error {
		info, err := killmail.Inspect(esi)
		if err == nil && info.ID != id {
			err = errors.New("killmail_id differs from its key")
		}
		var rec []byte
		if err == nil {
			hash := hashes[id]
			if hash == "" {
				noHash++
			}
			rec, err = killmail.Build(esi, killmail.HashZKB(hash))
		}
		if err != nil {
			invalid++
			h.Log.Warn("invalid killmail in the archive", "day", day, "killmail_id", id, "err", err)
			h.Metrics.historyKillmails.WithLabelValues("invalid").Inc()
			return nil
		}
		st.Archived++
		batch = append(batch, store.Killmail{ID: id, Day: info.Day, Record: rec})
		if len(batch) == historyBatch {
			return flush()
		}
		return nil
	})
	if errors.Is(err, r2z2.ErrNotFound) {
		st.Missing = true
		st.ImportedAt = h.Now().UTC()
		h.Log.Warn("no archive for the day", "day", day, "zkill_total", total)
		h.Metrics.historyDays.WithLabelValues("missing").Inc()
		if err := h.Store.SetDayState(day, st); err != nil {
			return storeError{err}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if len(batch) > 0 {
		if err := flush(); err != nil {
			return err
		}
	}
	st.ImportedAt = h.Now().UTC()
	if err := h.Store.SetDayState(day, st); err != nil {
		return storeError{err}
	}
	h.Metrics.historyDays.WithLabelValues("imported").Inc()
	h.Log.Info("day imported", "day", day, "zkill_total", total, "archived", st.Archived,
		"inserted", st.Inserted, "invalid", invalid, "without_hash", noHash, "took_ms", time.Since(start).Milliseconds())
	return nil
}

// coverage sets the gauges that say how much of the archive is in.
func (h *History) coverage(totals map[killmail.Day]int, states map[killmail.Day]store.DayState) {
	sum := 0
	for _, n := range totals {
		sum += n
	}
	h.Metrics.zkillKillmails.Set(float64(sum))
	h.Metrics.zkillDays.Set(float64(len(totals)))
	h.Metrics.daysImported.Set(float64(len(states)))
	var oldest killmail.Day
	for d := range states {
		if oldest == 0 || d < oldest {
			oldest = d
		}
	}
	if oldest != 0 {
		h.Metrics.oldestImported.Set(float64(oldest.Time().Unix()))
	}
}
