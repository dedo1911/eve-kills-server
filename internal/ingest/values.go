package ingest

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
	"github.com/dedo1911/eve-kills-server/internal/zkbprices"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

// Valuer computes zKillboard's values for the killmails that came from
// R2Z2's daily archive, which carry only the hash (package zkbvalue has the
// rule). It walks every stored killmail once, in ID order, keeping its
// position in the store, then takes the killmails the history import
// stores later, which it marks as pending. Killmails from the live feed are
// never touched: their zkb is zKillboard's.
//
// Prices come from zKillboard's /api/prices/{typeID}/, one request per type
// at Prices' rate, stored for good: a type is fetched again only for a
// killmail newer than its stored history covers.
//
// The same loop prices the item lines of every killmail (prices.go): with
// the values of an archived one, as the live feed stores one, and by a walk
// over those stored before the prices existed. One goroutine does it all,
// so the histories, their cache and the 12-hour refetch rule are shared
// without locks; live killmails go first at every turn.
type Valuer struct {
	Store  *store.Store
	Prices *zkbprices.Client
	// LoadSDE reads the static data the rule needs.
	LoadSDE func(ctx context.Context) (*zkbvalue.SDE, error)
	Log     *slog.Logger
	Metrics *Metrics
	// Batch is how many killmails one write takes (200).
	Batch int
	// Idle is the wait when nothing is pending (10 minutes).
	Idle time.Duration
	// CacheBytes bounds the price histories kept decoded in memory (64 MiB).
	CacheBytes int64
	// Settle is how old a pending killmail's day must be before it is
	// computed, so zKillboard's history has its day (48 hours).
	Settle time.Duration
	// FullHistoryBefore: killmails older than this are priced with the
	// whole history, as zKillboard recalculated them at some point; newer
	// ones with the history zKillboard had when they came in (see
	// zkbvalue.Pricer.FullHistory). Measured on samples of each period.
	FullHistoryBefore time.Time
	// Debounce is the wait after the live feed stores a killmail before it
	// is priced, so the killmails of a fight are priced together (5s).
	Debounce time.Duration
	// WalkBatch is how many records one step of the prices walk reads
	// (2000), and WalkSlice how long it may compute (5s), so the live
	// killmails wait at most that long behind it.
	WalkBatch int
	WalkSlice time.Duration

	ctx    context.Context
	pricer *zkbvalue.Pricer
	// livePricer and walkPricer price lines apart from the value pass:
	// each Pricer's memo is for one cutoff, and the three streams are at
	// different days.
	livePricer *zkbvalue.Pricer
	walkPricer *zkbvalue.Pricer
	cache      *seriesCache
	fresh      time.Time // a history fetched before this is too old for the killmail at hand
	refetch    map[int32]time.Time
	lastWarn   time.Time
}

func (v *Valuer) defaults() {
	if v.Batch <= 0 {
		v.Batch = 200
	}
	if v.Idle <= 0 {
		v.Idle = 10 * time.Minute
	}
	if v.CacheBytes <= 0 {
		v.CacheBytes = 64 << 20
	}
	if v.Settle <= 0 {
		v.Settle = 48 * time.Hour
	}
	if v.Debounce <= 0 {
		v.Debounce = 5 * time.Second
	}
	if v.WalkBatch <= 0 {
		v.WalkBatch = 2000
	}
	if v.WalkSlice <= 0 {
		v.WalkSlice = 5 * time.Second
	}
	if v.Log == nil {
		v.Log = slog.Default()
	}
	if v.Metrics == nil {
		v.Metrics = NewMetrics(nil)
	}
	v.cache = newSeriesCache(v.CacheBytes)
	v.refetch = map[int32]time.Time{}
}

// Run computes until ctx is done. It returns an error only when the store
// fails.
func (v *Valuer) Run(ctx context.Context) error {
	v.defaults()
	v.ctx = ctx
	var sde *zkbvalue.SDE
	for failures := 1; ctx.Err() == nil; failures++ {
		var err error
		if sde, err = v.LoadSDE(ctx); err == nil {
			break
		}
		wait := min(time.Duration(failures)*time.Minute, 10*time.Minute)
		v.Log.Warn("values: loading the SDE", "err", err, "retry_in", wait.String())
		sleep(ctx, wait)
	}
	if ctx.Err() != nil {
		return nil
	}
	v.pricer = &zkbvalue.Pricer{SDE: sde, History: v.history}
	v.livePricer = &zkbvalue.Pricer{SDE: sde, History: v.history}
	v.walkPricer = &zkbvalue.Pricer{SDE: sde, History: v.history}
	if n, err := v.Store.PriceCount(); err == nil {
		v.Metrics.priceTypes.Set(float64(n))
	}
	st, err := v.Store.ValuesState()
	if err != nil {
		return err
	}
	if !st.Done {
		last, err := v.Store.LastID()
		if err != nil {
			return err
		}
		v.Metrics.valuesTarget.Set(float64(last))
		v.Log.Info("values: walking the stored killmails", "after", st.After, "last_killmail_id", last, "types", len(sde.Types))
	}
	pst, err := v.Store.PricesState()
	if err != nil {
		return err
	}
	v.Metrics.linePricesAfter.Set(float64(pst.After))
	if pst.Done {
		v.Metrics.linePricesDone.Set(1)
	} else {
		last, err := v.Store.LastID()
		if err != nil {
			return err
		}
		v.Metrics.linePricesTarget.Set(float64(last))
		v.Log.Info("prices: walking the stored killmails", "after", pst.After, "last_killmail_id", last)
	}
	logged := time.Now()
	for ctx.Err() == nil {
		changed := v.Store.Changed()
		busy, err := v.step(ctx)
		if serr := failedStore(err); serr != nil {
			return serr
		}
		if err != nil {
			v.backoff(ctx, err)
			continue
		}
		if time.Since(logged) >= time.Minute {
			logged = time.Now()
			vst, _ := v.Store.ValuesState()
			pst, _ := v.Store.PricesState()
			if !vst.Done || !pst.Done {
				v.Log.Info("values: walking", "values_after", vst.After, "values_done", vst.Done,
					"prices_after", pst.After, "prices_done", pst.Done, "prices_pending", v.Store.PricesPending())
			}
		}
		if !busy {
			// Nothing to do: wait for the live feed, or Idle for the
			// archived killmails whose day settles.
			select {
			case <-ctx.Done():
			case <-changed:
				sleep(ctx, v.Debounce)
			case <-time.After(v.Idle):
			}
		}
	}
	return nil
}

// step does one turn of the loop: the live killmails waiting for prices,
// then a batch of the value pass, then one of the prices walk. busy is
// false when none of them had anything to do. A live killmail that could
// not be priced does not hold the rest up, unless zKillboard holds every
// request; its failure is returned at the end, for the backoff.
func (v *Valuer) step(ctx context.Context) (busy bool, err error) {
	n, liveErr := v.priceMarked(ctx)
	if liveErr != nil && (failedStore(liveErr) != nil || errors.Is(liveErr, zkbprices.ErrBlocked)) {
		return false, liveErr
	}
	busy = n > 0
	st, err := v.Store.ValuesState()
	if err != nil {
		return false, storeError{err}
	}
	v.Metrics.valuesAfter.Set(float64(st.After))
	if st.Done {
		v.Metrics.valuesDone.Set(1)
		n, err := v.pending(ctx)
		if err != nil {
			return false, err
		}
		busy = busy || n > 0
	} else {
		done, err := v.walk(ctx, st)
		if err != nil {
			return false, err
		}
		if done {
			v.Metrics.valuesDone.Set(1)
			v.Log.Info("values: walk done")
		}
		busy = true
	}
	pst, err := v.Store.PricesState()
	if err != nil {
		return false, storeError{err}
	}
	if !pst.Done {
		done, err := v.walkPrices(ctx, pst)
		if err != nil {
			return false, err
		}
		if done {
			v.Metrics.linePricesDone.Set(1)
			v.Log.Info("prices: walk done")
		}
		busy = true
	}
	return busy, liveErr
}

// errBatch stops a scan once a batch is full.
var errBatch = errors.New("batch full")

// walk computes the next batch of the walk and stores it with the new
// position. A failed computation stores what came before it. The records
// are read first and the iterator closed: computing waits on zKillboard,
// and an open iterator would keep Pebble from dropping the files the
// rewrite makes obsolete.
func (v *Valuer) walk(ctx context.Context, st store.ValuesState) (done bool, err error) {
	type item struct {
		id  int64
		rec []byte // nil for a killmail that is not from the archive
	}
	var batch []item
	history := 0
	_, _, err = v.Store.ScanRecords(st.After, 10*v.Batch, func(id int64, src store.Source, rec []byte) error {
		it := item{id: id}
		if src == store.SourceHistory {
			it.rec = append([]byte(nil), rec...)
			history++
		}
		batch = append(batch, it)
		if history >= v.Batch {
			return errBatch
		}
		return nil
	})
	if err != nil && !errors.Is(err, errBatch) {
		return false, storeError{err}
	}
	done = len(batch) == 0
	var out []store.Computed
	after := st.After
	var computeErr error
	for _, it := range batch {
		if ctx.Err() != nil {
			computeErr = ctx.Err()
			break
		}
		if it.rec != nil {
			newRec, prices, err := v.compute(it.rec, time.Time{})
			if err != nil {
				v.Metrics.linePrices.WithLabelValues("value", "missing").Inc()
				computeErr = fmt.Errorf("killmail %d: %w", it.id, err)
				break
			}
			out = append(out, store.Computed{ID: it.id, Record: newRec, Prices: prices})
			v.Metrics.valuesKillmails.WithLabelValues("computed").Inc()
		}
		after = it.id
	}
	next := store.ValuesState{After: after, Done: done}
	res, err := v.Store.PutComputed(out, &next)
	if err != nil {
		return false, storeError{err}
	}
	v.Metrics.addPrices("value", res.Written, res.Kept)
	return done, computeErr
}

// pending computes the killmails the history import marked, once their
// day has settled. It returns how many it handled.
func (v *Valuer) pending(ctx context.Context) (int, error) {
	ids, err := v.Store.PendingValues(v.Batch)
	if err != nil {
		return 0, storeError{err}
	}
	var out []store.Computed
	var firstErr error
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		rec, src, ok, err := v.Store.Get(id)
		if err != nil {
			return 0, storeError{err}
		}
		if !ok || src != store.SourceHistory {
			out = append(out, store.Computed{ID: id})
			v.Metrics.valuesKillmails.WithLabelValues("kept").Inc()
			continue
		}
		info, err := killmail.Inspect(rec)
		if err != nil {
			out = append(out, store.Computed{ID: id})
			continue
		}
		if time.Since(info.Time) < v.Settle {
			continue
		}
		newRec, prices, err := v.compute(rec, info.Time)
		if err != nil {
			v.Metrics.linePrices.WithLabelValues("value", "missing").Inc()
			firstErr = fmt.Errorf("killmail %d: %w", id, err)
			break
		}
		out = append(out, store.Computed{ID: id, Record: newRec, Prices: prices})
		v.Metrics.valuesKillmails.WithLabelValues("computed").Inc()
	}
	if len(out) > 0 {
		res, err := v.Store.PutComputed(out, nil)
		if err != nil {
			return 0, storeError{err}
		}
		v.Metrics.addPrices("value", res.Written, res.Kept)
	}
	return len(out), firstErr
}

// compute returns the record with its zkb replaced by the archive's hash
// and the computed values, and the prices of its lines from the same
// Pricer, so they are the ones the values were summed from.
func (v *Valuer) compute(rec []byte, killTime time.Time) ([]byte, map[int32]float64, error) {
	var k zkbvalue.Killmail
	if err := json.Unmarshal(rec, &k); err != nil {
		return nil, nil, err
	}
	v.prepare(v.pricer, &k)
	vals, err := v.pricer.Values(&k)
	if err != nil {
		return nil, nil, err
	}
	prices, err := v.pricer.Prices(&k)
	if err != nil {
		return nil, nil, err
	}
	// The zkb object is the record's last field (killmail.Build).
	i := bytes.LastIndex(rec, []byte(`,"zkb":`))
	var hash string
	if i >= 0 {
		var z struct {
			Hash string `json:"hash"`
		}
		json.Unmarshal(rec[i+7:len(rec)-1], &z)
		hash = z.Hash
	}
	zkb := zkbvalue.ZKB(hash, vals, v.pricer.SDE.Flags(&k))
	if i < 0 {
		out, err := killmail.Build(rec, zkb)
		return out, prices, err
	}
	out := make([]byte, 0, i+7+len(zkb)+1)
	out = append(out, rec[:i+7]...)
	out = append(out, zkb...)
	return append(out, '}'), prices, nil
}

// prepare sets how a killmail is priced: how fresh its histories must be,
// and whether with the whole history.
func (v *Valuer) prepare(p *zkbvalue.Pricer, k *zkbvalue.Killmail) {
	// A history must have been fetched after the kill's price day was
	// over; a day and a half of margin, as zKillboard adds a day the next.
	priceDay := k.Time.Add(-3601 * time.Second).UTC().Truncate(24 * time.Hour)
	v.fresh = priceDay.Add(36 * time.Hour)
	p.FullHistory = k.Time.Before(v.FullHistoryBefore)
}

// history is the Pricer's source: memory, then the store, then zKillboard.
func (v *Valuer) history(typeID int32) (*zkbvalue.Series, error) {
	if e, ok := v.cache.get(typeID); ok && !e.FetchedAt.Before(v.fresh) {
		return &e.Series, nil
	}
	var stale *zkbprices.Doc
	if b, ok, err := v.Store.Price(typeID); err != nil {
		return nil, storeError{err}
	} else if ok {
		if d, err := zkbprices.Decode(b); err == nil {
			if !d.FetchedAt.Before(v.fresh) {
				v.cache.put(typeID, d)
				return &d.Series, nil
			}
			stale = d
		}
	}
	// Too old for this killmail (or missing): fetch, but not the same type
	// twice in 12 hours, restarts included; a recent killmail then makes do
	// with what there is. That is every live killmail, whose day is not
	// over yet: its types are fetched once in 12 hours.
	if stale != nil {
		at, ok := v.refetch[typeID]
		if ok && time.Since(at) < 12*time.Hour || time.Since(stale.FetchedAt) < 12*time.Hour {
			v.cache.put(typeID, stale)
			return &stale.Series, nil
		}
	}
	d, err := v.Prices.Fetch(v.ctx, typeID)
	if err != nil {
		return nil, err
	}
	v.refetch[typeID] = time.Now()
	if err := v.Store.PutPrice(typeID, zkbprices.Encode(d)); err != nil {
		return nil, storeError{err}
	}
	if stale == nil {
		v.Metrics.priceTypes.Inc()
	}
	v.cache.put(typeID, d)
	return &d.Series, nil
}

// backoff waits after a failed computation: until zKillboard lets requests
// through again, or a minute.
func (v *Valuer) backoff(ctx context.Context, err error) {
	wait := time.Minute
	if until := v.Prices.BlockedUntil(); !until.IsZero() {
		wait = time.Until(until)
	}
	if time.Since(v.lastWarn) > 5*time.Minute {
		v.lastWarn = time.Now()
		v.Log.Warn("values: computation paused", "err", err, "retry_in", wait.Round(time.Second).String())
	}
	sleep(ctx, wait)
}

// failedStore returns the store failure inside err, which stops the
// Valuer, or nil.
func failedStore(err error) error {
	var se storeError
	if errors.As(err, &se) {
		return se.err
	}
	return nil
}

// seriesCache keeps decoded price histories, least recently used out first.
type seriesCache struct {
	max, size int64
	ll        *list.List
	m         map[int32]*list.Element
}

type cacheEntry struct {
	typeID int32
	doc    *zkbprices.Doc
	size   int64
}

func newSeriesCache(max int64) *seriesCache {
	return &seriesCache{max: max, ll: list.New(), m: map[int32]*list.Element{}}
}

func (c *seriesCache) get(typeID int32) (*zkbprices.Doc, bool) {
	if e, ok := c.m[typeID]; ok {
		c.ll.MoveToFront(e)
		return e.Value.(*cacheEntry).doc, true
	}
	return nil, false
}

func (c *seriesCache) put(typeID int32, d *zkbprices.Doc) {
	size := int64(64 + 12*len(d.Series.Days))
	if e, ok := c.m[typeID]; ok {
		old := e.Value.(*cacheEntry)
		c.size += size - old.size
		old.doc, old.size = d, size
		c.ll.MoveToFront(e)
	} else {
		c.m[typeID] = c.ll.PushFront(&cacheEntry{typeID, d, size})
		c.size += size
	}
	for c.size > c.max && c.ll.Len() > 1 {
		e := c.ll.Back()
		ce := e.Value.(*cacheEntry)
		c.ll.Remove(e)
		delete(c.m, ce.typeID)
		c.size -= ce.size
	}
}
