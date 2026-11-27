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

	ctx      context.Context
	pricer   *zkbvalue.Pricer
	cache    *seriesCache
	fresh    time.Time // a history fetched before this is too old for the killmail at hand
	refetch  map[int32]time.Time
	lastWarn time.Time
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
	logged := time.Now()
	for ctx.Err() == nil {
		st, err := v.Store.ValuesState()
		if err != nil {
			return err
		}
		v.Metrics.valuesAfter.Set(float64(st.After))
		if st.Done {
			v.Metrics.valuesDone.Set(1)
			n, err := v.pending(ctx)
			if err != nil {
				if serr := failedStore(err); serr != nil {
					return serr
				}
				v.backoff(ctx, err)
				continue
			}
			if n == 0 {
				sleep(ctx, v.Idle)
			}
			continue
		}
		done, err := v.walk(ctx, st)
		if serr := failedStore(err); serr != nil {
			return serr
		}
		if err != nil {
			v.backoff(ctx, err)
			continue
		}
		if done {
			v.Metrics.valuesDone.Set(1)
			v.Log.Info("values: walk done")
		}
		if time.Since(logged) >= time.Minute {
			logged = time.Now()
			st, _ := v.Store.ValuesState()
			v.Log.Info("values: walking", "after", st.After)
		}
	}
	return nil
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
			newRec, err := v.compute(it.rec, time.Time{})
			if err != nil {
				computeErr = fmt.Errorf("killmail %d: %w", it.id, err)
				break
			}
			out = append(out, store.Computed{ID: it.id, Record: newRec})
			v.Metrics.valuesKillmails.WithLabelValues("computed").Inc()
		}
		after = it.id
	}
	next := store.ValuesState{After: after, Done: done}
	if err := v.Store.PutComputed(out, &next); err != nil {
		return false, storeError{err}
	}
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
		newRec, err := v.compute(rec, info.Time)
		if err != nil {
			firstErr = fmt.Errorf("killmail %d: %w", id, err)
			break
		}
		out = append(out, store.Computed{ID: id, Record: newRec})
		v.Metrics.valuesKillmails.WithLabelValues("computed").Inc()
	}
	if len(out) > 0 {
		if err := v.Store.PutComputed(out, nil); err != nil {
			return 0, storeError{err}
		}
	}
	return len(out), firstErr
}

// compute returns the record with its zkb replaced by the archive's hash
// and the computed values. killTime, when known, decides how fresh the
// price histories must be.
func (v *Valuer) compute(rec []byte, killTime time.Time) ([]byte, error) {
	var k zkbvalue.Killmail
	if err := json.Unmarshal(rec, &k); err != nil {
		return nil, err
	}
	// A history must have been fetched after the kill's price day was
	// over; a day and a half of margin, as zKillboard adds a day the next.
	priceDay := k.Time.Add(-3601 * time.Second).UTC().Truncate(24 * time.Hour)
	v.fresh = priceDay.Add(36 * time.Hour)
	v.pricer.FullHistory = k.Time.Before(v.FullHistoryBefore)
	vals, err := v.pricer.Values(&k)
	if err != nil {
		return nil, err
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
		return killmail.Build(rec, zkb)
	}
	out := make([]byte, 0, i+7+len(zkb)+1)
	out = append(out, rec[:i+7]...)
	out = append(out, zkb...)
	return append(out, '}'), nil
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
	// twice in 12 hours; a recent killmail then makes do with what there is.
	if stale != nil {
		if at, ok := v.refetch[typeID]; ok && time.Since(at) < 12*time.Hour {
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
