package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// The price of every item line of a killmail (see zkbvalue.Pricer.Prices):
//
//	q <id:8>      the prices: <format:1> <n:uvarint>, then n times
//	              <type delta:uvarint> <cents:uvarint>, types ascending
//	a <id:8>      a killmail waiting for its prices: one from the live feed
//	              or its backfill (empty value), or one whose prices failed
//	              (<attempts:1> <next try:8 unix seconds>)
//	m prices      <version:1> <done:1> <after:8>: how far the walk over
//	              the killmails stored before the prices existed has got
//
// A killmail gets its q once and keeps it: whoever writes it first (the
// value pass with an archived killmail's values, the pricing of a live
// killmail, or the walk) wins, and a later write only clears the mark.
// q is written only when every type has a price. A killmail whose prices
// fail is marked with its attempts and tried again later, and given up
// after a few attempts (package ingest decides when).

const (
	prefixLinePrices   = 'q'
	prefixPricesMarked = 'a'
)

// pricesFormat is the first byte of a q value.
const pricesFormat = 1

// pricesVersion is the version of the walk. Open drops every q and starts
// the walk over when the stored one differs: hours of work on the whole
// archive, so bump it only when the stored prices are wrong.
const pricesVersion = 1

var keyPrices = []byte("m prices")

// PricesState is how far the walk over the killmails stored before the
// prices existed has got.
type PricesState struct {
	Done  bool
	After int64
}

// LinePrice is the price of one unit of a type on a killmail, in cents.
type LinePrice struct {
	Type  int32
	Cents uint64
}

// EncodePrices encodes the prices of a killmail's types (ISK, rounded to
// the cent here).
func EncodePrices(prices map[int32]float64) ([]byte, error) {
	types := make([]int32, 0, len(prices))
	for t, p := range prices {
		if t <= 0 {
			return nil, fmt.Errorf("store: price of type %d", t)
		}
		if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p*100 >= math.MaxInt64 {
			return nil, fmt.Errorf("store: price %v of type %d", p, t)
		}
		types = append(types, t)
	}
	sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })
	b := make([]byte, 0, 2+len(types)*6)
	b = append(b, pricesFormat)
	b = binary.AppendUvarint(b, uint64(len(types)))
	var prev int32
	for _, t := range types {
		b = binary.AppendUvarint(b, uint64(t-prev))
		b = binary.AppendUvarint(b, uint64(math.Round(prices[t]*100)))
		prev = t
	}
	return b, nil
}

// DecodePrices reads a q value.
func DecodePrices(b []byte) ([]LinePrice, error) {
	if len(b) < 2 || b[0] != pricesFormat {
		return nil, errors.New("store: unknown prices format")
	}
	b = b[1:]
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)) {
		return nil, errors.New("store: bad prices")
	}
	b = b[k:]
	out := make([]LinePrice, 0, n)
	var t uint64
	for range n {
		d, k := binary.Uvarint(b)
		if k <= 0 {
			return nil, errors.New("store: bad prices")
		}
		b = b[k:]
		c, k := binary.Uvarint(b)
		if k <= 0 {
			return nil, errors.New("store: bad prices")
		}
		b = b[k:]
		t += d
		if t == 0 || t > math.MaxInt32 {
			return nil, errors.New("store: bad prices")
		}
		out = append(out, LinePrice{Type: int32(t), Cents: c})
	}
	if len(b) != 0 {
		return nil, errors.New("store: bad prices")
	}
	return out, nil
}

// AppendPricesJSON appends a q value as a JSON object from type ID to ISK,
// {"587":1234.5,"2873":10.01}, in type order.
func AppendPricesJSON(dst, q []byte) ([]byte, error) {
	lines, err := DecodePrices(q)
	if err != nil {
		return dst, err
	}
	dst = append(dst, '{')
	for i, l := range lines {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, '"')
		dst = strconv.AppendInt(dst, int64(l.Type), 10)
		dst = append(dst, `":`...)
		dst = strconv.AppendFloat(dst, float64(l.Cents)/100, 'f', -1, 64)
	}
	return append(dst, '}'), nil
}

func (s *Store) openPrices() error {
	v, closer, err := s.db.Get(keyPrices)
	switch {
	case err == nil:
		current := len(v) == 10 && v[0] == pricesVersion
		closer.Close()
		if current {
			return s.countMarks()
		}
	case !errors.Is(err, pebble.ErrNotFound):
		return err
	}
	b := s.db.NewBatch()
	defer b.Close()
	if err := b.DeleteRange([]byte{prefixLinePrices}, []byte{prefixLinePrices + 1}, nil); err != nil {
		return err
	}
	b.Set(keyPrices, pricesValue(PricesState{}), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	return s.countMarks()
}

// countMarks loads how many killmails wait for their prices.
func (s *Store) countMarks() error {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixPricesMarked}))
	if err != nil {
		return err
	}
	var n int64
	for it.First(); it.Valid(); it.Next() {
		n++
	}
	s.pricesMarked.Store(n)
	return it.Close()
}

func pricesValue(st PricesState) []byte {
	v := make([]byte, 10)
	v[0] = pricesVersion
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint64(v[2:], uint64(st.After))
	return v
}

// PricesState returns how far the walk has got.
func (s *Store) PricesState() (PricesState, error) {
	v, closer, err := s.db.Get(keyPrices)
	if errors.Is(err, pebble.ErrNotFound) {
		return PricesState{}, nil
	}
	if err != nil {
		return PricesState{}, err
	}
	defer closer.Close()
	if len(v) != 10 {
		return PricesState{}, errors.New("store: bad prices state")
	}
	return PricesState{Done: v[1] == 1, After: int64(binary.BigEndian.Uint64(v[2:]))}, nil
}

// PricesPending returns how many killmails wait for their prices.
func (s *Store) PricesPending() int64 { return s.pricesMarked.Load() }

// Prices returns the stored q value of a killmail, for AppendPricesJSON.
func (s *Store) Prices(id int64) ([]byte, bool, error) {
	v, closer, err := s.db.Get(linePricesKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer closer.Close()
	return append([]byte(nil), v...), true, nil
}

// DayPriced reports whether every killmail of a day has its prices.
func (s *Store) DayPriced(day killmail.Day) (bool, error) {
	var prefix [5]byte
	prefix[0] = prefixDay
	binary.BigEndian.PutUint32(prefix[1:], uint32(day))
	it, err := s.db.NewIter(prefixBounds(prefix[:]))
	if err != nil {
		return false, err
	}
	defer it.Close()
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != 13 {
			continue
		}
		ok, err := s.HasPrices(int64(binary.BigEndian.Uint64(k[5:])))
		if err != nil || !ok {
			return false, err
		}
	}
	return true, it.Error()
}

// Marked reports whether a killmail waits for its prices.
func (s *Store) Marked(id int64) (bool, error) { return s.has(marksKey(id)) }

// HasPrices reports whether a killmail has its prices.
func (s *Store) HasPrices(id int64) (bool, error) { return s.has(linePricesKey(id)) }

func (s *Store) has(key []byte) (bool, error) {
	_, closer, err := s.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closer.Close()
	return true, nil
}

// Mark is a killmail waiting for its prices.
type Mark struct {
	ID int64
	// Retry is zero for a killmail never tried.
	Retry PriceRetry
}

// PriceRetry is how many times the prices of a killmail failed, and when
// to try again.
type PriceRetry struct {
	Attempts int
	Next     time.Time
}

func (r PriceRetry) value() []byte {
	if r.Attempts <= 0 {
		return nil
	}
	v := make([]byte, 9)
	v[0] = byte(min(r.Attempts, 255))
	binary.BigEndian.PutUint64(v[1:], uint64(r.Next.Unix()))
	return v
}

func readRetry(v []byte) PriceRetry {
	if len(v) != 9 {
		return PriceRetry{}
	}
	return PriceRetry{Attempts: int(v[0]), Next: time.Unix(int64(binary.BigEndian.Uint64(v[1:])), 0)}
}

// MarkedForPrices returns up to limit killmails above after that wait for
// their prices, in ID order.
func (s *Store) MarkedForPrices(after int64, limit int) ([]Mark, error) {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixPricesMarked}))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var out []Mark
	for ok := it.SeekGE(marksKey(after + 1)); ok && len(out) < limit; ok = it.Next() {
		if k := it.Key(); len(k) == 9 {
			out = append(out, Mark{ID: int64(binary.BigEndian.Uint64(k[1:])), Retry: readRetry(it.Value())})
		}
	}
	return out, it.Error()
}

// Priced is the prices of a killmail to store. With nil Prices, a Retry
// with attempts marks the killmail to be tried again then, and none only
// clears its mark (the killmail is gone, cannot be read, or is given up).
type Priced struct {
	ID     int64
	Prices map[int32]float64
	Retry  PriceRetry
}

// PricesResult counts what a write did with the prices it was given.
type PricesResult struct {
	// Written is how many killmails got their q.
	Written int
	// Kept is how many already had one, which stayed.
	Kept int
}

// PutPrices stores the prices of killmails that have none yet and clears
// their marks, with the walk's position when st is set: a killmail that
// already has its prices keeps them.
func (s *Store) PutPrices(items []Priced, st *PricesState) (PricesResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.db.NewBatch()
	defer b.Close()
	var res PricesResult
	var cleared int64
	changed := false
	for _, it := range items {
		if it.Prices == nil && it.Retry.Attempts > 0 {
			n, err := s.setMark(b, it.ID, it.Retry)
			if err != nil {
				return PricesResult{}, err
			}
			cleared -= n
			changed = true
			continue
		}
		if it.Prices != nil {
			written, err := s.setPrices(b, it.ID, it.Prices)
			if err != nil {
				return PricesResult{}, err
			}
			if written {
				res.Written++
			} else {
				res.Kept++
			}
		}
		n, err := s.clearMark(b, it.ID)
		if err != nil {
			return PricesResult{}, err
		}
		cleared += n
	}
	opt := pebble.NoSync
	if cleared != 0 || res.Written > 0 || changed {
		opt = pebble.Sync
	}
	if st != nil {
		b.Set(keyPrices, pricesValue(*st), nil)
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

// setPrices adds a killmail's q to b unless it has one already: the first
// prices written stay. Called with mu held, which every writer of q holds,
// so nothing writes it between the check and the commit.
func (s *Store) setPrices(b *pebble.Batch, id int64, prices map[int32]float64) (written bool, err error) {
	key := linePricesKey(id)
	known, err := s.has(key)
	if err != nil || known {
		return false, err
	}
	v, err := EncodePrices(prices)
	if err != nil {
		return false, fmt.Errorf("killmail %d: %w", id, err)
	}
	b.Set(key, v, nil)
	return true, nil
}

// clearMark deletes a killmail's mark in b, returning 1 if it had one.
// Called with mu held.
func (s *Store) clearMark(b *pebble.Batch, id int64) (int64, error) {
	key := marksKey(id)
	known, err := s.has(key)
	if err != nil || !known {
		return 0, err
	}
	b.Delete(key, nil)
	return 1, nil
}

// setMark marks a killmail without prices to be tried again, returning 1
// if it had no mark; one that has prices gets its mark cleared instead
// (-1 if it had one). Called with mu held.
func (s *Store) setMark(b *pebble.Batch, id int64, r PriceRetry) (int64, error) {
	if priced, err := s.has(linePricesKey(id)); err != nil {
		return 0, err
	} else if priced {
		n, err := s.clearMark(b, id)
		return -n, err
	}
	key := marksKey(id)
	marked, err := s.has(key)
	if err != nil {
		return 0, err
	}
	b.Set(key, r.value(), nil)
	if marked {
		return 0, nil
	}
	return 1, nil
}

// markForPrices adds a mark to b for a feed killmail without prices,
// returning 1 if it adds one. Called with mu held.
func (s *Store) markForPrices(b *pebble.Batch, id int64) (int64, error) {
	if priced, err := s.has(linePricesKey(id)); err != nil || priced {
		return 0, err
	}
	key := marksKey(id)
	if marked, err := s.has(key); err != nil || marked {
		return 0, err
	}
	b.Set(key, nil, nil)
	return 1, nil
}

func linePricesKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixLinePrices
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}

func marksKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixPricesMarked
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}
