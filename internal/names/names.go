// Package names puts on killmails the names wanderer-kills put on them, for
// the compatibility layer (package wk): characters, corporations and
// alliances from ESI's /universe/names, a batch of up to 1000 IDs per
// request; corporation and alliance tickers from /corporations/{id} and
// /alliances/{id}, fetched in the background; ship names from
// eve-sde-server. Everything is cached in the store.
//
// Nothing here may stall a stream: every lookup runs under the caller's
// deadline, and a name that is not known in time is left out. ESI's error
// budget (100 errors a minute per IP) is shared with every other client in
// the cluster, vip-portal-be among them, so lookups stop while it is low.
package names

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Entity is what the cache knows of a character, corporation or alliance.
type Entity struct {
	Name     string `json:"n,omitempty"`
	Ticker   string `json:"t,omitempty"`
	Category string `json:"c,omitempty"`
	// Missing is set when ESI refused the ID on its own.
	Missing  bool  `json:"x,omitempty"`
	At       int64 `json:"at"`
	TickerAt int64 `json:"ta,omitempty"`
}

// Resolver looks names up.
type Resolver struct {
	Store     *store.Store
	ESI       string // https://esi.evetech.net
	SDE       string // eve-sde-server; empty leaves ship names out
	HTTP      *http.Client
	UserAgent string
	Log       *slog.Logger
	// Limiter paces every ESI request; tickers wait behind names.
	Limiter *rate.Limiter
	// ErrorFloor stops ESI requests while X-ESI-Error-Limit-Remain is at
	// or below it, until the window resets.
	ErrorFloor int
	// TTL is how long a name is trusted, TickerTTL a ticker, MissingTTL a
	// refusal.
	TTL, TickerTTL, MissingTTL time.Duration
	Metrics                    *Metrics

	once     sync.Once
	mu       sync.Mutex
	mem      map[int64]Entity
	types    map[int64]string
	tickerQ  chan int64
	queued   map[int64]bool
	remain   atomic.Int64
	resetAt  atomic.Int64
	tickerOn atomic.Bool
}

// maxMem bounds the in-memory copy of the cache; past it entries are
// dropped at random (the store keeps them all).
const maxMem = 200_000

// compatibilityDate pins ESI's behaviour, as every new route asks.
const compatibilityDate = "2026-11-19"

func (r *Resolver) init() {
	r.once.Do(func() {
		if r.HTTP == nil {
			r.HTTP = &http.Client{Timeout: 15 * time.Second}
		}
		if r.ESI == "" {
			r.ESI = "https://esi.evetech.net"
		}
		if r.Log == nil {
			r.Log = slog.Default()
		}
		if r.Limiter == nil {
			r.Limiter = rate.NewLimiter(10, 1)
		}
		if r.ErrorFloor <= 0 {
			r.ErrorFloor = 50
		}
		if r.TTL <= 0 {
			r.TTL = 7 * 24 * time.Hour
		}
		if r.TickerTTL <= 0 {
			r.TickerTTL = 30 * 24 * time.Hour
		}
		if r.MissingTTL <= 0 {
			r.MissingTTL = 24 * time.Hour
		}
		if r.Metrics == nil {
			r.Metrics = NewMetrics(nil)
		}
		r.mem = map[int64]Entity{}
		r.types = map[int64]string{}
		r.tickerQ = make(chan int64, 10_000)
		r.queued = map[int64]bool{}
		r.remain.Store(100)
	})
}

// Entities returns what is known of the IDs, asking ESI for those not
// cached (or stale) until ctx is done. IDs with nothing known are left out.
func (r *Resolver) Entities(ctx context.Context, ids []int64) map[int64]Entity {
	r.init()
	now := time.Now()
	out := make(map[int64]Entity, len(ids))
	var cold []int64
	seen := map[int64]bool{}
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		r.mu.Lock()
		e, ok := r.mem[id]
		r.mu.Unlock()
		if !ok {
			cold = append(cold, id)
			continue
		}
		out[id] = e
	}
	if len(cold) > 0 {
		recs, err := r.Store.Names(cold)
		if err != nil {
			r.Log.Warn("names: reading the cache", "err", err)
		}
		for id, v := range recs {
			var e Entity
			if json.Unmarshal(v, &e) == nil {
				out[id] = e
				r.remember(id, e)
			}
		}
	}
	var ask []int64
	for id := range seen {
		e, ok := out[id]
		switch {
		case !ok:
			ask = append(ask, id)
		case e.Missing:
			if now.Sub(time.Unix(e.At, 0)) > r.MissingTTL {
				ask = append(ask, id)
			}
		case now.Sub(time.Unix(e.At, 0)) > r.TTL:
			ask = append(ask, id)
		}
	}
	r.Metrics.lookups.WithLabelValues("cached").Add(float64(len(seen) - len(ask)))
	if len(ask) > 0 {
		slices.Sort(ask)
		got := r.fetchNames(ctx, ask)
		for id, e := range got {
			out[id] = e
		}
	}
	for id, e := range out {
		if e.Missing {
			delete(out, id)
			continue
		}
		if (e.Category == "corporation" || e.Category == "alliance") &&
			(e.TickerAt == 0 || now.Sub(time.Unix(e.TickerAt, 0)) > r.TickerTTL) {
			r.queueTicker(id)
		}
	}
	return out
}

// fetchNames asks /universe/names for ids, a batch at a time. A batch ESI
// refuses (one ID it doesn't know makes it refuse all) is split in half
// until the bad IDs are alone, and those are remembered as missing.
func (r *Resolver) fetchNames(ctx context.Context, ids []int64) map[int64]Entity {
	out := map[int64]Entity{}
	for len(ids) > 0 {
		n := min(len(ids), 1000)
		r.resolveBatch(ctx, ids[:n], out)
		ids = ids[n:]
		if ctx.Err() != nil {
			break
		}
	}
	if len(out) > 0 {
		recs := make(map[int64][]byte, len(out))
		for id, e := range out {
			if b, err := json.Marshal(e); err == nil {
				recs[id] = b
			}
			r.remember(id, e)
		}
		if err := r.Store.PutNames(recs); err != nil {
			r.Log.Warn("names: writing the cache", "err", err)
		}
	}
	return out
}

func (r *Resolver) resolveBatch(ctx context.Context, ids []int64, out map[int64]Entity) {
	if len(ids) == 0 || ctx.Err() != nil {
		return
	}
	body, _ := json.Marshal(ids)
	var res []struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		Category string `json:"category"`
	}
	status, err := r.esi(ctx, http.MethodPost, "/universe/names", body, &res)
	now := time.Now().Unix()
	switch {
	case err == nil:
		r.Metrics.lookups.WithLabelValues("esi").Add(float64(len(ids)))
		for _, x := range res {
			e := r.cachedTickers(x.ID)
			e.Name, e.Category, e.At, e.Missing = x.Name, x.Category, now, false
			out[x.ID] = e
		}
	case status == http.StatusNotFound && len(ids) == 1:
		r.Metrics.lookups.WithLabelValues("missing").Inc()
		out[ids[0]] = Entity{Missing: true, At: now}
	case status == http.StatusNotFound:
		half := len(ids) / 2
		r.resolveBatch(ctx, ids[:half], out)
		r.resolveBatch(ctx, ids[half:], out)
	default:
		r.Metrics.lookups.WithLabelValues("failed").Add(float64(len(ids)))
		if !errors.Is(err, errBudget) && ctx.Err() == nil {
			r.Log.Warn("names: /universe/names", "ids", len(ids), "status", status, "err", err)
		}
	}
}

// cachedTickers keeps a ticker already known when the name is refreshed.
func (r *Resolver) cachedTickers(id int64) Entity {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.mem[id]
	return Entity{Ticker: e.Ticker, TickerAt: e.TickerAt}
}

func (r *Resolver) remember(id int64, e Entity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.mem) >= maxMem {
		for k := range r.mem {
			delete(r.mem, k)
			if len(r.mem) < maxMem*9/10 {
				break
			}
		}
	}
	r.mem[id] = e
}

func (r *Resolver) queueTicker(id int64) {
	if !r.tickerOn.Load() {
		return
	}
	r.mu.Lock()
	if r.queued[id] {
		r.mu.Unlock()
		return
	}
	r.queued[id] = true
	r.mu.Unlock()
	select {
	case r.tickerQ <- id:
	default:
		r.mu.Lock()
		delete(r.queued, id)
		r.mu.Unlock()
	}
}

// RunTickers fetches the tickers of the corporations and alliances queued
// by Entities, one at a time, until ctx is done.
func (r *Resolver) RunTickers(ctx context.Context) {
	r.init()
	r.tickerOn.Store(true)
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-r.tickerQ:
			r.fetchTicker(ctx, id)
			r.mu.Lock()
			delete(r.queued, id)
			r.mu.Unlock()
		}
	}
}

func (r *Resolver) fetchTicker(ctx context.Context, id int64) {
	r.mu.Lock()
	e, ok := r.mem[id]
	r.mu.Unlock()
	if !ok || (e.Category != "corporation" && e.Category != "alliance") {
		return
	}
	var res struct {
		Name   string `json:"name"`
		Ticker string `json:"ticker"`
	}
	path := "/corporations/" + strconv.FormatInt(id, 10)
	if e.Category == "alliance" {
		path = "/alliances/" + strconv.FormatInt(id, 10)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	status, err := r.esi(ctx, http.MethodGet, path, nil, &res)
	if err != nil {
		r.Metrics.tickers.WithLabelValues("failed").Inc()
		if status == http.StatusNotFound {
			// Closed corporations and alliances still answer; a 404 is
			// rare. Do not ask again for a while.
			e.TickerAt = time.Now().Unix()
			r.store(id, e)
		}
		return
	}
	r.Metrics.tickers.WithLabelValues("fetched").Inc()
	e.Ticker, e.TickerAt = res.Ticker, time.Now().Unix()
	if res.Name != "" {
		e.Name = res.Name
	}
	r.store(id, e)
}

func (r *Resolver) store(id int64, e Entity) {
	r.remember(id, e)
	if b, err := json.Marshal(e); err == nil {
		if err := r.Store.PutNames(map[int64][]byte{id: b}); err != nil {
			r.Log.Warn("names: writing the cache", "err", err)
		}
	}
}

var errBudget = errors.New("names: ESI error budget low, waiting for the window")

// esi makes one request, keeping ESI's error budget. status is 0 when no
// answer came.
func (r *Resolver) esi(ctx context.Context, method, path string, body []byte, into any) (int, error) {
	if r.remain.Load() <= int64(r.ErrorFloor) && time.Now().Unix() < r.resetAt.Load() {
		r.Metrics.budgetHold.Inc()
		return 0, errBudget
	}
	if err := r.Limiter.Wait(ctx); err != nil {
		return 0, err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(r.ESI, "/")+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", r.UserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Compatibility-Date", compatibilityDate)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if v, err := strconv.Atoi(resp.Header.Get("X-Esi-Error-Limit-Remain")); err == nil {
		r.remain.Store(int64(v))
	}
	if v, err := strconv.Atoi(resp.Header.Get("X-Esi-Error-Limit-Reset")); err == nil {
		r.resetAt.Store(time.Now().Unix() + int64(v) + 1)
	}
	if resp.StatusCode == 420 {
		r.remain.Store(0)
	}
	r.Metrics.esiRequests.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, fmt.Errorf("ESI %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(into)
}

// Types returns the names of ship and item types, from eve-sde-server.
// Types the server does not know are left out; a failed request is not
// remembered.
func (r *Resolver) Types(ctx context.Context, ids []int64) map[int64]string {
	r.init()
	out := make(map[int64]string, len(ids))
	var ask []int64
	r.mu.Lock()
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if name, ok := r.types[id]; ok {
			if name != "" {
				out[id] = name
			}
			continue
		}
		if !slices.Contains(ask, id) {
			ask = append(ask, id)
		}
	}
	r.mu.Unlock()
	if len(ask) == 0 || r.SDE == "" {
		return out
	}
	body, _ := json.Marshal(map[string][]int64{"keys": ask})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(r.SDE, "/")+"/v1/tables/types/batch?fields=typeID,name&lang=en", bytes.NewReader(body))
	if err != nil {
		return out
	}
	req.Header.Set("User-Agent", r.UserAgent)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		r.Metrics.sdeRequests.WithLabelValues("0").Inc()
		return out
	}
	defer resp.Body.Close()
	r.Metrics.sdeRequests.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()
	if resp.StatusCode != http.StatusOK {
		return out
	}
	var res map[string]struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ask {
		name := res[strconv.FormatInt(id, 10)].Name
		// An answer without the type is remembered as nameless, so it is
		// not asked again on every killmail.
		r.types[id] = name
		if name != "" {
			out[id] = name
		}
	}
	return out
}
