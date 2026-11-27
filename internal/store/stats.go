package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/stats"
)

// Statistics per character, corporation and alliance (package stats has
// the keys). Every stored killmail is counted once:
//
//	x <id:8>      a killmail stored after the stats backfill's position,
//	              counted when stored; empty value
//	m stats       <version:1> <done:1> <after:8>: the stats backfill's position
//
// A killmail is counted when the backfill is done, when its ID is at or
// below the backfill's position, or when it has an x mark. Storing a new
// killmail adds its contribution (and the mark when the backfill has yet to
// pass it); storing a counted killmail again subtracts the old copy's and
// adds the new one's; an uncounted one is left to the backfill, which
// reads whatever copy is stored when it gets there.

const prefixCounted = 'x'

// statsVersion is the layout of the statistics. Open drops statistics of
// another version and the backfill counts everything again.
//
// 2: the members of corporations and alliances (w keys).
const statsVersion = 2

var keyStats = []byte("m stats")

// StatsState is how far the stats backfill has got.
type StatsState struct {
	Done  bool
	After int64
}

func (s *Store) openStats() error {
	v, closer, err := s.db.Get(keyStats)
	switch {
	case err == nil:
		current := len(v) == 10 && v[0] == statsVersion
		st := StatsState{Done: len(v) == 10 && v[1] == 1}
		if len(v) == 10 {
			st.After = int64(binary.BigEndian.Uint64(v[2:]))
		}
		closer.Close()
		if current {
			s.statsDone.Store(st.Done)
			s.statsAfter.Store(st.After)
			return nil
		}
	case !errors.Is(err, pebble.ErrNotFound):
		return err
	}
	b := s.db.NewBatch()
	defer b.Close()
	for _, p := range []byte{stats.PrefixTotals, stats.PrefixRecent, stats.PrefixShips, stats.PrefixSystems, stats.PrefixMembers, prefixCounted} {
		if err := b.DeleteRange([]byte{p}, []byte{p + 1}, nil); err != nil {
			return err
		}
	}
	b.Set(keyStats, statsValue(StatsState{}), nil)
	return b.Commit(pebble.Sync)
}

func statsValue(st StatsState) []byte {
	v := make([]byte, 10)
	v[0] = statsVersion
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint64(v[2:], uint64(st.After))
	return v
}

// StatsState returns how far the stats backfill has got.
func (s *Store) StatsState() StatsState {
	return StatsState{Done: s.statsDone.Load(), After: s.statsAfter.Load()}
}

func countedKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixCounted
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}

// counted reports whether a stored killmail is in the statistics. Called
// with mu held.
func (s *Store) counted(id int64) (bool, error) {
	if s.statsDone.Load() || id <= s.statsAfter.Load() {
		return true, nil
	}
	_, closer, err := s.db.Get(countedKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closer.Close()
	return true, nil
}

// addStats adds a killmail's contribution to b, times sign.
func (s *Store) addStats(b *pebble.Batch, id int64, rec []byte, sign int64) {
	err := stats.Contribution(rec, sign, stats.RecentFrom(time.Now()), func(k, v []byte) {
		b.Merge(k, v, nil)
	})
	if err != nil {
		s.log.Warn("stats: unreadable killmail", "killmail_id", id, "err", err)
	}
}

// statsNew counts a killmail being stored for the first time. Called with
// mu held.
func (s *Store) statsNew(b *pebble.Batch, id int64, rec []byte) {
	s.addStats(b, id, rec, 1)
	if !s.statsDone.Load() && id > s.statsAfter.Load() {
		b.Set(countedKey(id), nil, nil)
	}
}

// statsReplace moves a counted killmail from its old copy to its new one.
// Called with mu held.
func (s *Store) statsReplace(b *pebble.Batch, id int64, old, rec []byte) error {
	ok, err := s.counted(id)
	if err != nil || !ok {
		return err
	}
	s.addStats(b, id, old, -1)
	s.addStats(b, id, rec, 1)
	return nil
}

// current returns a copy of the stored record of a killmail and where it
// came from.
func (s *Store) current(id int64) (rec []byte, src Source, ok bool, err error) {
	return s.Get(id)
}

// StatsBackfill counts up to n stored killmails after the backfill's
// position and moves the position past them. Killmails stored meanwhile
// carry an x mark and are skipped (the mark goes: the position covers them
// now). Done is set when no killmail is left.
func (s *Store) StatsBackfill(n int) (st StatsState, counted int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st = s.StatsState()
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
		_, closer, gerr := s.db.Get(countedKey(id))
		switch {
		case gerr == nil:
			closer.Close()
			b.Delete(countedKey(id), nil)
		case errors.Is(gerr, pebble.ErrNotFound):
			s.addStats(b, id, rec, 1)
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
	b.Set(keyStats, statsValue(st), nil)
	opt := pebble.NoSync
	if st.Done {
		opt = pebble.Sync
	}
	if err := b.Commit(opt); err != nil {
		return st, counted, err
	}
	s.statsAfter.Store(st.After)
	s.statsDone.Store(st.Done)
	return st, counted, nil
}

// StatsTotals returns an entity's totals (package stats has the fields);
// ok is false when it has none.
func (s *Store) StatsTotals(kind byte, entity int64) (t []int64, ok bool, err error) {
	v, closer, err := s.db.Get(stats.TotalsKey(kind, entity))
	if errors.Is(err, pebble.ErrNotFound) {
		return make([]int64, stats.Points+1), false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer closer.Close()
	t, err = stats.Decode(v, stats.Points+1)
	return t, err == nil, err
}

// StatsRecent sums an entity's days from from to to, both included.
func (s *Store) StatsRecent(kind byte, entity int64, from, to time.Time) ([]int64, error) {
	out := make([]int64, stats.RecentISKLost+1)
	for d := from.UTC().Truncate(24 * time.Hour); !d.After(to); d = d.AddDate(0, 0, 1) {
		v, closer, err := s.db.Get(stats.RecentKey(killmail.DayOf(d), kind, entity))
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		day, err := stats.Decode(v, len(out))
		closer.Close()
		if err != nil {
			return nil, err
		}
		for i := range out {
			out[i] += day[i]
		}
	}
	return out, nil
}

// StatsTop returns the n first rows, by kills then losses, of one of an
// entity's lists: stats.PrefixShips, stats.PrefixSystems or
// stats.PrefixMembers.
func (s *Store) StatsTop(list, kind byte, entity int64, n int) ([]stats.Top, error) {
	p := stats.ListPrefix(list, kind, entity)
	it, err := s.db.NewIter(prefixBounds(p))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	top := stats.TopOf(n)
	for it.First(); it.Valid(); it.Next() {
		if len(it.Key()) != len(p)+4 {
			continue
		}
		v, err := it.ValueAndErr()
		if err != nil {
			return nil, err
		}
		if err := top.Add(it.Key(), v); err != nil {
			return nil, err
		}
	}
	return top.Rows(), it.Error()
}

// PruneRecent drops the recent days before a day.
func (s *Store) PruneRecent(before killmail.Day) error {
	lo := []byte{stats.PrefixRecent}
	hi := make([]byte, 5)
	hi[0] = stats.PrefixRecent
	binary.BigEndian.PutUint32(hi[1:], uint32(before))
	return s.db.DeleteRange(lo, hi, pebble.NoSync)
}
