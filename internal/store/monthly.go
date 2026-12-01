package store

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/stats"
)

// Monthly statistics per character, corporation and alliance (package
// stats has the keys, b and f). Every stored killmail is counted once, by
// the rule of the totals (stats.go) with a state of its own:
//
//	e <id:8>      a killmail stored after the monthly backfill's position,
//	              counted when stored; empty value
//	m monthly     <version:1> <done:1> <after:8>: the monthly backfill's position
//
// A new monthlyVersion drops b, f and e and counts the archive again,
// without touching the totals.

const prefixMonthlyCounted = 'e'

// monthlyVersion is the layout of the monthly statistics.
const monthlyVersion = 1

var keyMonthly = []byte("m monthly")

// MonthlyState is how far the monthly backfill has got.
type MonthlyState struct {
	Done  bool
	After int64
}

func (s *Store) openMonthly() error {
	v, closer, err := s.db.Get(keyMonthly)
	switch {
	case err == nil:
		current := len(v) == 10 && v[0] == monthlyVersion
		st := MonthlyState{Done: len(v) == 10 && v[1] == 1}
		if len(v) == 10 {
			st.After = int64(binary.BigEndian.Uint64(v[2:]))
		}
		closer.Close()
		if current {
			s.monthlyDone.Store(st.Done)
			s.monthlyAfter.Store(st.After)
			return nil
		}
	case !errors.Is(err, pebble.ErrNotFound):
		return err
	}
	b := s.db.NewBatch()
	defer b.Close()
	for _, p := range []byte{stats.PrefixMonths, stats.PrefixKilled, prefixMonthlyCounted} {
		if err := b.DeleteRange([]byte{p}, []byte{p + 1}, nil); err != nil {
			return err
		}
	}
	b.Set(keyMonthly, monthlyValue(MonthlyState{}), nil)
	return b.Commit(pebble.Sync)
}

func monthlyValue(st MonthlyState) []byte {
	v := make([]byte, 10)
	v[0] = monthlyVersion
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint64(v[2:], uint64(st.After))
	return v
}

// MonthlyState returns how far the monthly backfill has got.
func (s *Store) MonthlyState() MonthlyState {
	return MonthlyState{Done: s.monthlyDone.Load(), After: s.monthlyAfter.Load()}
}

func monthlyCountedKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixMonthlyCounted
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}

// monthlyCounted reports whether a stored killmail is in the monthly
// statistics. Called with mu held.
func (s *Store) monthlyCounted(id int64) (bool, error) {
	if s.monthlyDone.Load() || id <= s.monthlyAfter.Load() {
		return true, nil
	}
	_, closer, err := s.db.Get(monthlyCountedKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closer.Close()
	return true, nil
}

// addMonthly adds a killmail's monthly contribution to b, times sign.
func (s *Store) addMonthly(b *pebble.Batch, id int64, rec []byte, sign int64) {
	err := stats.MonthlyContribution(rec, sign, func(k, v []byte) {
		b.Merge(k, v, nil)
	})
	if err != nil {
		s.log.Warn("monthly: unreadable killmail", "killmail_id", id, "err", err)
	}
}

// monthlyNew counts a killmail being stored for the first time. Called
// with mu held.
func (s *Store) monthlyNew(b *pebble.Batch, id int64, rec []byte) {
	s.addMonthly(b, id, rec, 1)
	if !s.monthlyDone.Load() && id > s.monthlyAfter.Load() {
		b.Set(monthlyCountedKey(id), nil, nil)
	}
}

// monthlyReplace moves a counted killmail from its old copy to its new
// one: its value and points can change. Called with mu held.
func (s *Store) monthlyReplace(b *pebble.Batch, id int64, old, rec []byte) error {
	ok, err := s.monthlyCounted(id)
	if err != nil || !ok {
		return err
	}
	s.addMonthly(b, id, old, -1)
	s.addMonthly(b, id, rec, 1)
	return nil
}

// MonthlyBackfill counts up to n stored killmails after the backfill's
// position, in ID order, and moves the position past them. Killmails with
// an e mark were counted when stored: the mark goes. Done is set when no
// killmail is left.
func (s *Store) MonthlyBackfill(n int) (st MonthlyState, counted int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st = s.MonthlyState()
	if st.Done {
		return st, 0, nil
	}
	it, err := s.db.NewIter(prefixBounds([]byte{prefixKillmail}))
	if err != nil {
		return st, 0, err
	}
	b := s.db.NewBatch()
	defer b.Close()
	ok := it.SeekGE(killmailKey(st.After + 1))
	scanned := 0
	for ; ok && scanned < n; ok = it.Next() {
		k := it.Key()
		if len(k) != 9 {
			continue
		}
		id := int64(binary.BigEndian.Uint64(k[1:]))
		rec, _, derr := decodeRecord(it.Value())
		if derr != nil {
			it.Close()
			return st, counted, fmt.Errorf("killmail %d: %w", id, derr)
		}
		_, closer, gerr := s.db.Get(monthlyCountedKey(id))
		switch {
		case gerr == nil:
			closer.Close()
			b.Delete(monthlyCountedKey(id), nil)
		case errors.Is(gerr, pebble.ErrNotFound):
			s.addMonthly(b, id, rec, 1)
			counted++
		default:
			it.Close()
			return st, counted, gerr
		}
		st.After = id
		scanned++
	}
	if err := it.Close(); err != nil {
		return st, counted, err
	}
	st.Done = !ok
	b.Set(keyMonthly, monthlyValue(st), nil)
	opt := pebble.NoSync
	if st.Done {
		opt = pebble.Sync
	}
	if err := b.Commit(opt); err != nil {
		return st, counted, err
	}
	s.monthlyAfter.Store(st.After)
	s.monthlyDone.Store(st.Done)
	return st, counted, nil
}

// Month is one month of an entity's statistics (stats.Month* fields).
type Month struct {
	Month  uint32 // yyyymm
	Values []int64
}

// MonthlyMonths returns an entity's months, oldest first, leaving out the
// ones whose sums are all back to zero.
func (s *Store) MonthlyMonths(kind byte, entity int64) ([]Month, error) {
	var out []Month
	err := s.scanList(stats.ListPrefix(stats.PrefixMonths, kind, entity), func(last uint32, v []byte) error {
		vals, err := stats.Decode(v, stats.MonthLen)
		if err != nil {
			return err
		}
		for _, x := range vals {
			if x != 0 {
				out = append(out, Month{Month: last, Values: vals})
				break
			}
		}
		return nil
	})
	return out, err
}

// ShipTypes returns, by ship type, what an entity killed (from f) and
// lost (the losses of u).
func (s *Store) ShipTypes(kind byte, entity int64) (killed, lost map[int64]int64, err error) {
	killed, lost = map[int64]int64{}, map[int64]int64{}
	err = s.scanList(stats.ListPrefix(stats.PrefixKilled, kind, entity), func(t uint32, v []byte) error {
		vals, err := stats.Decode(v, 1)
		if err != nil {
			return err
		}
		if vals[0] > 0 {
			killed[int64(t)] = vals[0]
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	err = s.scanList(stats.ListPrefix(stats.PrefixShips, kind, entity), func(t uint32, v []byte) error {
		vals, err := stats.Decode(v, 2)
		if err != nil {
			return err
		}
		if vals[1] > 0 {
			lost[int64(t)] = vals[1]
		}
		return nil
	})
	return killed, lost, err
}

// scanList calls fn with the last four bytes of each key of an entity's
// list and its value.
func (s *Store) scanList(prefix []byte, fn func(last uint32, v []byte) error) error {
	it, err := s.db.NewIter(prefixBounds(prefix))
	if err != nil {
		return err
	}
	defer it.Close()
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != len(prefix)+4 {
			continue
		}
		v, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if err := fn(binary.BigEndian.Uint32(k[len(prefix):]), v); err != nil {
			return err
		}
	}
	return it.Error()
}
