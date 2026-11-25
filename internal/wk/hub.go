package wk

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Hub sends every killmail the live feed stores to the stream and channel
// subscribers, once: zKillboard sends a reprocessed killmail again, and
// wanderer-kills passed it on only the first time.
type Hub struct {
	Store  *store.Store
	Shaper *Shaper
	Log    *slog.Logger
	// NameTimeout bounds the name lookups of a live killmail.
	NameTimeout time.Duration
	Metrics     *Metrics

	mu     sync.Mutex
	subs   map[*Sub]struct{}
	closed bool
	recent recent
}

// Sub is one subscriber: a stream or a channel.
type Sub struct {
	C      chan *Shaped
	filter func(*Shaped) bool
	done   chan struct{}
	once   sync.Once
}

// Done is closed when the hub drops the subscriber: it fell behind, or the
// hub stopped.
func (s *Sub) Done() <-chan struct{} { return s.done }

func (s *Sub) close() { s.once.Do(func() { close(s.done) }) }

// subBuffer is how many killmails a subscriber may have waiting before it
// counts as stuck and is dropped.
const subBuffer = 1000

// Subscribe adds a subscriber; filter, when set, picks its killmails.
func (h *Hub) Subscribe(filter func(*Shaped) bool) *Sub {
	s := &Sub{C: make(chan *Shaped, subBuffer), filter: filter, done: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[*Sub]struct{}{}
	}
	if h.closed {
		s.close()
		return s
	}
	h.subs[s] = struct{}{}
	return s
}

// Unsubscribe removes a subscriber.
func (h *Hub) Unsubscribe(s *Sub) {
	h.mu.Lock()
	delete(h.subs, s)
	h.mu.Unlock()
	s.close()
}

func (h *Hub) broadcast(k *Shaped) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.filter != nil && !s.filter(k) {
			continue
		}
		select {
		case s.C <- k:
		default:
			h.Log.Warn("compat: dropping a subscriber that fell behind")
			h.Metrics.dropped.Inc()
			delete(h.subs, s)
			s.close()
		}
	}
}

// Run follows what the live feed stores until ctx is done, then drops
// every subscriber.
func (h *Hub) Run(ctx context.Context) {
	if h.NameTimeout <= 0 {
		h.NameTimeout = 3 * time.Second
	}
	if h.Metrics == nil {
		h.Metrics = NewMetrics(nil)
	}
	defer func() {
		h.mu.Lock()
		h.closed = true
		for s := range h.subs {
			s.close()
		}
		h.subs = nil
		h.mu.Unlock()
	}()
	go h.refreshRecent(ctx)

	// Start at the head: wanderer-kills sent only what came in while a
	// client was connected; the past is the preload's job.
	last, _ := h.Store.LastSequence()
	sent := map[int64]time.Time{}
	for ctx.Err() == nil {
		changed := h.Store.Changed()
		var entries []store.FeedEntry
		err := h.Store.ScanFeed(last, 500, func(e store.FeedEntry) error {
			e.Record = append([]byte(nil), e.Record...)
			entries = append(entries, e)
			return nil
		})
		if err != nil {
			h.Log.Error("compat: reading the feed", "err", err)
		}
		var recs [][]byte
		for _, e := range entries {
			last = e.Sequence
			if _, ok := sent[e.ID]; ok {
				continue
			}
			sent[e.ID] = time.Now()
			recs = append(recs, e.Record)
		}
		if len(recs) > 0 {
			nctx, cancel := context.WithTimeout(ctx, h.NameTimeout)
			shaped := h.Shaper.Shape(nctx, recs)
			cancel()
			for _, k := range shaped {
				h.recent.add(k.SystemID, k.ID, k.Time)
				h.broadcast(k)
				h.Metrics.live.Inc()
			}
		}
		if len(entries) == 500 {
			continue
		}
		for id, t := range sent {
			if time.Since(t) > 24*time.Hour {
				delete(sent, id)
			}
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-time.After(time.Minute):
		}
	}
}

// recent indexes the killmails of the last day by system, for the preload.
type recent struct {
	mu       sync.Mutex
	bySystem map[int64][]recentKill
}

type recentKill struct {
	id int64
	at time.Time
}

const recentWindow = 24 * time.Hour

func (r *recent) add(system, id int64, at time.Time) {
	if time.Since(at) > recentWindow {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bySystem == nil {
		r.bySystem = map[int64][]recentKill{}
	}
	list := r.bySystem[system]
	for _, k := range list {
		if k.id == id {
			return
		}
	}
	r.bySystem[system] = append(list, recentKill{id, at})
}

func (r *recent) replace(m map[int64][]recentKill) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Keep what came in live while the rebuild ran.
	for system, list := range r.bySystem {
		for _, k := range list {
			if !slices.ContainsFunc(m[system], func(x recentKill) bool { return x.id == k.id }) &&
				time.Since(k.at) <= recentWindow {
				m[system] = append(m[system], k)
			}
		}
	}
	r.bySystem = m
}

// newest returns up to n killmail IDs of the system from the last day,
// newest first.
func (r *recent) newest(system int64, n int) []int64 {
	r.mu.Lock()
	list := slices.Clone(r.bySystem[system])
	r.mu.Unlock()
	slices.SortFunc(list, func(a, b recentKill) int { return b.at.Compare(a.at) })
	var out []int64
	for _, k := range list {
		if time.Since(k.at) > recentWindow {
			break
		}
		out = append(out, k.id)
		if len(out) == n {
			break
		}
	}
	return out
}

// refreshRecent rebuilds the index from the store every ten minutes, so it
// also holds what the history import and the backfill brought in.
func (h *Hub) refreshRecent(ctx context.Context) {
	for {
		start := time.Now()
		m := map[int64][]recentKill{}
		n := 0
		today := killmail.DayOf(time.Now())
		for _, day := range []killmail.Day{killmail.DayOf(time.Now().Add(-24 * time.Hour)), today} {
			err := h.Store.ScanDay(day, func(id int64, rec []byte) error {
				r, err := parse(rec)
				if err != nil || time.Since(r.Time) > recentWindow {
					return nil
				}
				m[r.SystemID] = append(m[r.SystemID], recentKill{id, r.Time})
				n++
				return ctx.Err()
			})
			if err != nil && ctx.Err() == nil {
				h.Log.Warn("compat: indexing the last day", "err", err)
			}
		}
		if ctx.Err() != nil {
			return
		}
		systems := len(m)
		// m belongs to the index from here on.
		h.recent.replace(m)
		h.Log.Debug("compat: last day indexed", "killmails", n, "systems", systems, "took_ms", time.Since(start).Milliseconds())
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Minute):
		}
	}
}

// Preload returns, for each system, up to perSystem killmails of the last
// day, newest first, shaped with the names known before ctx is done.
func (h *Hub) Preload(ctx context.Context, systems []int64, perSystem int) map[int64][]*Shaped {
	type want struct {
		system int64
		ids    []int64
	}
	var wants []want
	var recs [][]byte
	for _, s := range systems {
		ids := h.recent.newest(s, perSystem)
		if len(ids) == 0 {
			continue
		}
		wants = append(wants, want{s, ids})
		for _, id := range ids {
			rec, _, ok, err := h.Store.Get(id)
			if err == nil && ok {
				recs = append(recs, rec)
			}
		}
	}
	if len(recs) == 0 {
		return nil
	}
	byID := map[int64]*Shaped{}
	for _, k := range h.Shaper.Shape(ctx, recs) {
		byID[k.ID] = k
	}
	out := make(map[int64][]*Shaped, len(wants))
	for _, w := range wants {
		for _, id := range w.ids {
			if k, ok := byID[id]; ok {
				out[w.system] = append(out[w.system], k)
			}
		}
	}
	return out
}
