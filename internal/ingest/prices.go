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
//   - a killmail whose prices fail, from any of these, is marked with its
//     attempts and priceMarked tries it again later, until it gives up;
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

// priceMarked prices the killmails marked for it: from the live feed and
// its backfill, and those whose prices failed before, once their next try
// is due. A killmail whose prices fail is tried again later, each wait
// four times the last, and given up after PriceAttempts: its mark goes,
// it is counted failed and logged, and the others go on meanwhile. Only a
// hold of zKillboard (429, 403) ends the round, without counting an
// attempt, and comes back as the error, with a store failure. It returns
// how many killmails it priced or let go, and sets nextRetry.
func (v *Valuer) priceMarked(ctx context.Context) (int, error) {
	var after int64
	handled := 0
	v.nextRetry = time.Time{}
	for ctx.Err() == nil {
		marks, err := v.Store.MarkedForPrices(after, v.Batch)
		if err != nil {
			return handled, storeError{err}
		}
		if len(marks) == 0 {
			break
		}
		var out []store.Priced
		kept, done := 0, 0
		var blocked error
		now := time.Now()
		for _, mk := range marks {
			if ctx.Err() != nil {
				break
			}
			id := mk.ID
			after = id
			if mk.Retry.Next.After(now) {
				if v.nextRetry.IsZero() || mk.Retry.Next.Before(v.nextRetry) {
					v.nextRetry = mk.Retry.Next
				}
				continue
			}
			if ok, err := v.Store.HasPrices(id); err != nil {
				return handled, storeError{err}
			} else if ok {
				out = append(out, store.Priced{ID: id})
				kept++
				done++
				continue
			}
			rec, _, ok, err := v.Store.Get(id)
			if err != nil {
				return handled, storeError{err}
			}
			if !ok {
				out = append(out, store.Priced{ID: id})
				done++
				continue
			}
			prices, err := v.priceRecord(v.livePricer, rec)
			var bad errUnreadable
			switch {
			case err == nil:
				out = append(out, store.Priced{ID: id, Prices: prices})
				done++
			case failedStore(err) != nil:
				return handled, err
			case errors.Is(err, zkbprices.ErrBlocked):
				blocked = fmt.Errorf("killmail %d: %w", id, err)
			case ctx.Err() != nil:
			case errors.As(err, &bad):
				v.Log.Warn("prices: unreadable killmail, given up", "killmail_id", id, "err", err)
				v.Metrics.linePrices.WithLabelValues("live", "failed").Inc()
				out = append(out, store.Priced{ID: id})
				done++
			default:
				attempts := mk.Retry.Attempts + 1
				if attempts >= v.PriceAttempts {
					v.Log.Warn("prices: given up", "killmail_id", id, "err", err, "attempts", attempts)
					v.Metrics.linePrices.WithLabelValues("live", "failed").Inc()
					out = append(out, store.Priced{ID: id})
					done++
					continue
				}
				r := v.retry(attempts)
				v.Log.Warn("prices: failed, trying again later", "killmail_id", id, "err", err, "attempts", attempts,
					"retry_at", r.Next.UTC().Format(time.RFC3339))
				v.Metrics.linePrices.WithLabelValues("live", "missing").Inc()
				out = append(out, store.Priced{ID: id, Retry: r})
				if v.nextRetry.IsZero() || r.Next.Before(v.nextRetry) {
					v.nextRetry = r.Next
				}
			}
			if blocked != nil {
				break
			}
		}
		if len(out) > 0 {
			res, err := v.Store.PutPrices(out, nil)
			if err != nil {
				return handled, storeError{err}
			}
			v.Metrics.addPrices("live", res.Written, res.Kept+kept)
		}
		handled += done
		if blocked != nil {
			return handled, blocked
		}
		if len(marks) < v.Batch {
			break
		}
	}
	return handled, nil
}

// walkPrices prices the next records of the walk and stores them with the
// new position. It reads WalkBatch records, closes the iterator, then
// computes for at most WalkSlice. A killmail whose prices fail is marked
// to be tried again like a live one (priceMarked) and the walk goes on
// past it; only a hold of zKillboard stops it there, to start again from
// it.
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
	var stop error
	for _, it := range batch {
		if ctx.Err() != nil || time.Since(start) > v.WalkSlice {
			break
		}
		if it.rec != nil {
			marked, err := v.Store.Marked(it.id)
			if err != nil {
				return false, storeError{err}
			}
			if ok, err := v.Store.HasPrices(it.id); err != nil {
				return false, storeError{err}
			} else if ok {
				kept++
			} else if !marked {
				// A marked killmail is priceMarked's, with its attempts.
				prices, err := v.priceRecord(v.walkPricer, it.rec)
				var bad errUnreadable
				switch {
				case err == nil:
					out = append(out, store.Priced{ID: it.id, Prices: prices})
				case failedStore(err) != nil:
					return false, err
				case errors.Is(err, zkbprices.ErrBlocked):
					stop = fmt.Errorf("killmail %d: %w", it.id, err)
				case ctx.Err() != nil:
					stop = ctx.Err()
				case errors.As(err, &bad):
					v.Log.Warn("prices: unreadable killmail, given up", "killmail_id", it.id, "err", err)
					v.Metrics.linePrices.WithLabelValues("walk", "failed").Inc()
				default:
					r := v.retry(1)
					v.Log.Warn("prices: failed, trying again later", "killmail_id", it.id, "err", err, "attempts", 1,
						"retry_at", r.Next.UTC().Format(time.RFC3339))
					v.Metrics.linePrices.WithLabelValues("walk", "missing").Inc()
					out = append(out, store.Priced{ID: it.id, Retry: r})
				}
				if stop != nil {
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
	if errors.Is(stop, context.Canceled) || errors.Is(stop, context.DeadlineExceeded) {
		stop = nil
	}
	return done, stop
}

// computed reports whether a record's zkb has computed values: the value
// pass has been over the archived killmail.
func computed(rec []byte) bool {
	i := bytes.LastIndex(rec, []byte(`,"zkb":`))
	return i >= 0 && bytes.Contains(rec[i:], []byte(`"computed":true`))
}
