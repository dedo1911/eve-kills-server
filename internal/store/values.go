package store

import (
	"encoding/binary"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

// Computed values of archived killmails (see package zkbvalue), and in
// PutComputed the prices of their lines (prices.go):
//
//	p <type:4>    zKillboard's price history of a type (zkbprices.Encode)
//	v <id:8>      an archived killmail stored after the value pass walked
//	              past it, waiting for its values; empty value
//	m values      <version:1> <done:1> <after:8>: how far the walk over
//	              the stored killmails has got
//
// The pass walks every stored killmail once, in ID order, and rewrites the
// archived ones with values. Killmails the history import stores later get
// a v marker in the same batch, and the pass takes them from there.

const (
	prefixPrice   = 'p'
	prefixPending = 'v'
)

// valuesVersion is the version of the value computation. Open starts the
// walk over when the stored one differs, so every archived killmail is
// computed again.
//
// 2: no totalDroppableValue before killmail 21112472, as on zKillboard.
// 3: points, npc, solo and awox too.
const valuesVersion = 3

var keyValues = []byte("m values")

// ValuesState is how far the value pass has walked.
type ValuesState struct {
	Done  bool
	After int64
}

func (s *Store) openValues() error {
	v, closer, err := s.db.Get(keyValues)
	if err == nil {
		current := len(v) == 10 && v[0] == valuesVersion
		closer.Close()
		if current {
			return nil
		}
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	return s.db.Set(keyValues, valuesValue(ValuesState{}), pebble.Sync)
}

func valuesValue(st ValuesState) []byte {
	v := make([]byte, 10)
	v[0] = valuesVersion
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint64(v[2:], uint64(st.After))
	return v
}

// ValuesState returns how far the value pass has walked.
func (s *Store) ValuesState() (ValuesState, error) {
	v, closer, err := s.db.Get(keyValues)
	if errors.Is(err, pebble.ErrNotFound) {
		return ValuesState{}, nil
	}
	if err != nil {
		return ValuesState{}, err
	}
	defer closer.Close()
	if len(v) != 10 {
		return ValuesState{}, errors.New("store: bad values state")
	}
	return ValuesState{Done: v[1] == 1, After: int64(binary.BigEndian.Uint64(v[2:]))}, nil
}

// Price returns the stored price history of a type.
func (s *Store) Price(typeID int32) ([]byte, bool, error) {
	v, closer, err := s.db.Get(priceKey(typeID))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer closer.Close()
	return append([]byte(nil), v...), true, nil
}

// PutPrice stores the price history of a type. Not synced: a lost one is
// fetched again.
func (s *Store) PutPrice(typeID int32, b []byte) error {
	return s.db.Set(priceKey(typeID), b, pebble.NoSync)
}

// PriceCount returns how many types have a stored price history.
func (s *Store) PriceCount() (int, error) {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixPrice}))
	if err != nil {
		return 0, err
	}
	n := 0
	for it.First(); it.Valid(); it.Next() {
		n++
	}
	return n, it.Close()
}

// ScanRecords calls fn for up to max stored killmails with an ID above
// after, in ID order, with where each came from. The record is valid only
// during the call. last is the last ID seen; scanned is 0 at the end.
func (s *Store) ScanRecords(after int64, max int, fn func(id int64, src Source, rec []byte) error) (last int64, scanned int, err error) {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixKillmail}))
	if err != nil {
		return after, 0, err
	}
	defer it.Close()
	last = after
	for ok := it.SeekGE(killmailKey(after + 1)); ok && scanned < max; ok = it.Next() {
		k := it.Key()
		if len(k) != 9 {
			continue
		}
		id := int64(binary.BigEndian.Uint64(k[1:]))
		rec, src, err := decodeRecord(it.Value())
		if err != nil {
			return last, scanned, err
		}
		if err := fn(id, src, rec); err != nil {
			return last, scanned, err
		}
		last = id
		scanned++
	}
	return last, scanned, it.Error()
}

// PendingValues returns up to limit killmail IDs waiting for values.
func (s *Store) PendingValues(limit int) ([]int64, error) {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixPending}))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var out []int64
	for it.First(); it.Valid() && len(out) < limit; it.Next() {
		if k := it.Key(); len(k) == 9 {
			out = append(out, int64(binary.BigEndian.Uint64(k[1:])))
		}
	}
	return out, it.Error()
}

// Computed is a killmail rewritten with values, and the prices of its
// lines the values were summed from. A nil Record only clears its pending
// mark. When its prices failed, Prices is nil and PricesRetry says when to
// try them again: the record is written all the same.
type Computed struct {
	ID          int64
	Record      []byte
	Prices      map[int32]float64
	PricesRetry PriceRetry
}

// PutComputed stores rewritten archived killmails and clears their pending
// marks, with the walk's position when st is set. A killmail whose stored
// copy no longer comes from the archive (the live feed or its backfill
// replaced it meanwhile) keeps that copy. Only values change: the
// participants, the system and the ships stay, so neither the participant
// nor the search index gets new entries here; the value index moves the
// killmail to its new value. The prices go in the same batch as the record, and only
// with it, unless the killmail already has prices (see PutPrices).
func (s *Store) PutComputed(items []Computed, st *ValuesState) (PricesResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.db.NewBatch()
	defer b.Close()
	iw := s.newIntelWriter(b)
	var res PricesResult
	var cleared int64
	for _, c := range items {
		if c.Record != nil {
			old, src, known, err := s.current(c.ID)
			if err != nil {
				return PricesResult{}, err
			}
			if known && src == SourceHistory {
				b.Set(killmailKey(c.ID), encodeRecord(SourceHistory, c.Record), nil)
				if err := s.statsReplace(b, c.ID, old, c.Record); err != nil {
					return PricesResult{}, err
				}
				if err := s.monthlyReplace(b, c.ID, old, c.Record); err != nil {
					return PricesResult{}, err
				}
				if err := iw.replace(c.ID, old, c.Record); err != nil {
					return PricesResult{}, err
				}
				if err := s.activityReplace(b, c.ID, old, c.Record); err != nil {
					return PricesResult{}, err
				}
				s.valueReplace(b, c.ID, old, c.Record)
				if c.Prices != nil {
					written, err := s.setPrices(b, c.ID, c.Prices)
					if err != nil {
						return PricesResult{}, err
					}
					if written {
						res.Written++
					} else {
						res.Kept++
					}
					n, err := s.clearMark(b, c.ID)
					if err != nil {
						return PricesResult{}, err
					}
					cleared += n
				} else if c.PricesRetry.Attempts > 0 || !c.PricesRetry.Next.IsZero() {
					n, err := s.setMark(b, c.ID, c.PricesRetry)
					if err != nil {
						return PricesResult{}, err
					}
					cleared -= n
				}
			}
		}
		b.Delete(pendingKey(c.ID), nil)
	}
	opt := pebble.NoSync
	if st != nil {
		b.Set(keyValues, valuesValue(*st), nil)
		if st.Done {
			opt = pebble.Sync
		}
	}
	if err := b.Commit(opt); err != nil {
		return PricesResult{}, err
	}
	s.pricesMarked.Add(-cleared)
	return res, nil
}

func priceKey(typeID int32) []byte {
	k := make([]byte, 5)
	k[0] = prefixPrice
	binary.BigEndian.PutUint32(k[1:], uint32(typeID))
	return k
}

func pendingKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixPending
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}
