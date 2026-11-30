package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/store"
	"github.com/dedo1911/eve-kills-server/internal/zkbprices"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

// The prices of every item line of a killmail (store's q), computed with
// the Pricer of the value pass at the kill's time:
//
//   - an archived killmail gets them from the value pass, in the batch
//     that writes its values (Valuer.compute);
//   - a killmail from the live feed or its backfill is marked when stored,
//     and priceMarked prices it a few seconds later (Debounce), without
//     touching its zkb, which stays zKillboard's;
//   - the killmails stored before the prices existed are priced by
//     walkPrices, in ID order, from the position in m prices. It leaves
//     archived killmails without values to the value pass.
//
// Whoever writes a killmail's prices first wins: the store writes q only
// where there is none (store.PutPrices).

// errUnreadable marks a record the rule cannot read: its prices are given
// up rather than tried again forever.
type errUnreadable struct{ err error }

func (e errUnreadable) Error() string { return "unreadable killmail: " + e.err.Error() }

// priceRecord prices the lines of a stored record with p.
func (v *Valuer) priceRecord(p *zkbvalue.Pricer, rec []byte) (map[int32]float64, error) {
	var k zkbvalue.Killmail
	if err := json.Unmarshal(rec, &k); err != nil {
		return nil, errUnreadable{err}
	}
	if k.Time.IsZero() {
		return nil, errUnreadable{errors.New("no killmail_time")}
	}
	v.prepare(p, &k)
	return p.Prices(&k)
}

// priceMarked prices the killmails the live feed and its backfill marked.
// A killmail whose history cannot be had now keeps its mark and the others
// go on, except while zKillboard holds requests, which ends the round. It
// returns how many marks it cleared, and the first failure.
func (v *Valuer) priceMarked(ctx context.Context) (int, error) {
	var after int64
	handled := 0
	var firstErr error
	for ctx.Err() == nil {
		ids, err := v.Store.MarkedForPrices(after, v.Batch)
		if err != nil {
			return handled, storeError{err}
		}
		if len(ids) == 0 {
			break
		}
		var out []store.Priced
		kept, blocked := 0, false
		for _, id := range ids {
			if ctx.Err() != nil {
				break
			}
			after = id
			if ok, err := v.Store.HasPrices(id); err != nil {
				return handled, storeError{err}
			} else if ok {
				out = append(out, store.Priced{ID: id})
				kept++
				continue
			}
			rec, _, ok, err := v.Store.Get(id)
			if err != nil {
				return handled, storeError{err}
			}
			if !ok {
				out = append(out, store.Priced{ID: id})
				continue
			}
			prices, err := v.priceRecord(v.livePricer, rec)
			var bad errUnreadable
			switch {
			case errors.As(err, &bad):
				v.Log.Warn("prices: unreadable killmail", "killmail_id", id, "err", err)
				out = append(out, store.Priced{ID: id})
				continue
			case err != nil:
				if serr := failedStore(err); serr != nil {
					return handled, err
				}
				v.Metrics.linePrices.WithLabelValues("live", "missing").Inc()
				if firstErr == nil {
					firstErr = fmt.Errorf("killmail %d: %w", id, err)
				}
				blocked = errors.Is(err, zkbprices.ErrBlocked)
			default:
				out = append(out, store.Priced{ID: id, Prices: prices})
			}
			if blocked {
				break
			}
		}
		if len(out) > 0 {
			res, err := v.Store.PutPrices(out, nil)
			if err != nil {
				return handled, storeError{err}
			}
			v.Metrics.addPrices("live", res.Written, res.Kept+kept)
			handled += len(out)
		}
		if blocked || len(ids) < v.Batch {
			break
		}
	}
	return handled, firstErr
}

// walkPrices prices the next records of the walk and stores them with the
// new position. It reads WalkBatch records, closes the iterator, then
// computes for at most WalkSlice. The position never moves past a
// killmail whose prices could not be had: the next step starts there.
func (v *Valuer) walkPrices(ctx context.Context, st store.PricesState) (done bool, err error) {
	type item struct {
		id  int64
		rec []byte
	}
	var batch []item
	_, _, err = v.Store.ScanRecords(st.After, v.WalkBatch, func(id int64, src store.Source, rec []byte) error {
		it := item{id: id}
		// An archived killmail without values gets its prices from the
		// value pass, with them.
		if src == store.SourceLive || computed(rec) {
			it.rec = append([]byte(nil), rec...)
		}
		batch = append(batch, it)
		return nil
	})
	if err != nil {
		return false, storeError{err}
	}
	done = len(batch) == 0
	var out []store.Priced
	after := st.After
	start := time.Now()
	kept := 0
	var priceErr error
	for _, it := range batch {
		if ctx.Err() != nil || time.Since(start) > v.WalkSlice {
			break
		}
		if it.rec != nil {
			if ok, err := v.Store.HasPrices(it.id); err != nil {
				return false, storeError{err}
			} else if ok {
				kept++
			} else {
				prices, err := v.priceRecord(v.walkPricer, it.rec)
				var bad errUnreadable
				switch {
				case errors.As(err, &bad):
					v.Log.Warn("prices: unreadable killmail", "killmail_id", it.id, "err", err)
				case err != nil:
					if serr := failedStore(err); serr != nil {
						return false, err
					}
					v.Metrics.linePrices.WithLabelValues("walk", "missing").Inc()
					priceErr = fmt.Errorf("killmail %d: %w", it.id, err)
				default:
					out = append(out, store.Priced{ID: it.id, Prices: prices})
				}
				if priceErr != nil {
					break
				}
			}
		}
		after = it.id
	}
	next := store.PricesState{After: after, Done: done}
	res, err := v.Store.PutPrices(out, &next)
	if err != nil {
		return false, storeError{err}
	}
	v.Metrics.addPrices("walk", res.Written, res.Kept+kept)
	v.Metrics.linePricesAfter.Set(float64(after))
	return done, priceErr
}

// computed reports whether a record's zkb has computed values: the value
// pass has been over the archived killmail.
func computed(rec []byte) bool {
	i := bytes.LastIndex(rec, []byte(`,"zkb":`))
	return i >= 0 && bytes.Contains(rec[i:], []byte(`"computed":true`))
}
