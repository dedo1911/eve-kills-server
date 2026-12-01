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

// Activity heatmap statistics (package stats has the keys, H). The
// killmails of the days kept (stats.ActivityFrom on) are counted once each,
// with the position in day order, as Pilot Intel's are:
//
//	G <id:8>      a killmail stored after the activity backfill's position,
//	              counted when stored; empty value
//	m activity    <version:1> <done:1> <day:4> <after:8>: the backfill's position
//
// A killmail is counted when the backfill is done, when its day and ID are
// at or before the position, or when it has a G mark. A day before
// ActivityFrom is never counted, and the expiry drops the keys of the days
// that fall out. The values of a killmail that is stored again (value
// pass, live copy) are moved: its old contribution comes back and the new
// one is added, so the ISK follows and nothing counts twice.

const prefixActivityCounted = 'G'

// activityVersion is the layout of the activity keys. Open drops them at
// another version and the backfill counts the days kept again.
const activityVersion = 1

var keyActivity = []byte("m activity")

// ActivityState is how far the activity backfill has got: every killmail up
// to Day and After (an ID) in day order is counted.
type ActivityState struct {
	Done  bool
	Day   killmail.Day
	After int64
}

func (s *Store) openActivity() error {
	v, closer, err := s.db.Get(keyActivity)
	switch {
	case err == nil:
		st, ok := decodeActivityState(v)
		closer.Close()
		if ok {
			s.setActivityState(st)
			return nil
		}
	case !errors.Is(err, pebble.ErrNotFound):
		return err
	}
	b := s.db.NewBatch()
	defer b.Close()
	for _, p := range []byte{prefixActivityCounted, stats.PrefixActivity} {
		if err := b.DeleteRange([]byte{p}, []byte{p + 1}, nil); err != nil {
			return err
		}
	}
	b.Set(keyActivity, activityValue(ActivityState{}), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	s.setActivityState(ActivityState{})
	return nil
}

func decodeActivityState(v []byte) (ActivityState, bool) {
	if len(v) != 14 || v[0] != activityVersion {
		return ActivityState{}, false
	}
	return ActivityState{
		Done:  v[1] == 1,
		Day:   killmail.Day(binary.BigEndian.Uint32(v[2:])),
		After: int64(binary.BigEndian.Uint64(v[6:])),
	}, true
}

func activityValue(st ActivityState) []byte {
	v := make([]byte, 14)
	v[0] = activityVersion
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint32(v[2:], uint32(st.Day))
	binary.BigEndian.PutUint64(v[6:], uint64(st.After))
	return v
}

func (s *Store) setActivityState(st ActivityState) {
	s.activityDay.Store(uint32(st.Day))
	s.activityAfter.Store(st.After)
	s.activityDone.Store(st.Done)
}

// ActivityState returns how far the activity backfill has got.
func (s *Store) ActivityState() ActivityState {
	return ActivityState{Done: s.activityDone.Load(), Day: killmail.Day(s.activityDay.Load()), After: s.activityAfter.Load()}
}

// ActivityStored returns how many killmails were counted as they were
// stored since the start; ActivityBackfill counts the others.
func (s *Store) ActivityStored() int64 { return s.activityStored.Load() }

func activityCountedKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixActivityCounted
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}

// activityAhead reports whether a killmail is past the backfill's position.
func (s *Store) activityAhead(day killmail.Day, id int64) bool {
	d := killmail.Day(s.activityDay.Load())
	return day > d || day == d && id > s.activityAfter.Load()
}

// activityCounted reports whether a stored killmail of a kept day is
// counted. Called with mu held.
func (s *Store) activityCounted(day killmail.Day, id int64) (bool, error) {
	if s.activityDone.Load() || !s.activityAhead(day, id) {
		return true, nil
	}
	_, closer, err := s.db.Get(activityCountedKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closer.Close()
	return true, nil
}

func (s *Store) addActivity(b *pebble.Batch, id int64, rec []byte, sign int64, from killmail.Day) {
	err := stats.ActivityContribution(rec, sign, from, func(k, v []byte) {
		b.Merge(k, v, nil)
	})
	if err != nil {
		s.log.Warn("activity: unreadable killmail", "killmail_id", id, "err", err)
	}
}

// activityNew counts a killmail stored for the first time, and marks it
// when the backfill has yet to pass it. It returns 1 when it counted it.
// Called with mu held.
func (s *Store) activityNew(b *pebble.Batch, km Killmail) int64 {
	from := stats.ActivityFrom(time.Now())
	if km.Day < from {
		return 0
	}
	s.addActivity(b, km.ID, km.Record, 1, from)
	if !s.activityDone.Load() && s.activityAhead(km.Day, km.ID) {
		b.Set(activityCountedKey(km.ID), nil, nil)
	}
	return 1
}

// activityReplace moves a counted killmail from its old copy to its new
// one: its value can change. Called with mu held.
func (s *Store) activityReplace(b *pebble.Batch, id int64, old, rec []byte) error {
	info, err := killmail.Inspect(old)
	from := stats.ActivityFrom(time.Now())
	if err != nil || info.Day < from {
		return nil
	}
	ok, err := s.activityCounted(info.Day, id)
	if err != nil || !ok {
		return err
	}
	s.addActivity(b, id, old, -1, from)
	s.addActivity(b, id, rec, 1, from)
	return nil
}

// ActivityBackfill counts up to n stored killmails of the days kept, in day
// and ID order after the backfill's position, and moves the position past
// them. A killmail with a G mark was counted when stored: the mark goes,
// since the position covers it now. Done is set when none is left.
func (s *Store) ActivityBackfill(n int) (st ActivityState, counted int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st = s.ActivityState()
	if st.Done {
		return st, 0, nil
	}
	from := stats.ActivityFrom(time.Now())
	b := s.db.NewBatch()
	defer b.Close()
	start := dayKey(st.Day, st.After+1)
	if st.Day < from {
		start = dayKey(from, 0)
	}
	it, err := s.db.NewIter(prefixBounds([]byte{prefixDay}))
	if err != nil {
		return st, 0, err
	}
	ok := it.SeekGE(start)
	scanned := 0
	for ; ok && scanned < n; ok = it.Next() {
		k := it.Key()
		if len(k) != 13 {
			continue
		}
		day := killmail.Day(binary.BigEndian.Uint32(k[1:5]))
		id := int64(binary.BigEndian.Uint64(k[5:]))
		_, closer, gerr := s.db.Get(activityCountedKey(id))
		switch {
		case gerr == nil:
			closer.Close()
			b.Delete(activityCountedKey(id), nil)
		case errors.Is(gerr, pebble.ErrNotFound):
			rec, _, known, err := s.Get(id)
			if err != nil {
				it.Close()
				return st, counted, err
			}
			if !known {
				break
			}
			s.addActivity(b, id, rec, 1, from)
			counted++
		default:
			it.Close()
			return st, counted, gerr
		}
		st.Day, st.After = day, id
		scanned++
	}
	if err := it.Close(); err != nil {
		return st, counted, err
	}
	st.Done = !ok
	b.Set(keyActivity, activityValue(st), nil)
	opt := pebble.NoSync
	if st.Done {
		opt = pebble.Sync
	}
	if err := b.Commit(opt); err != nil {
		return st, counted, err
	}
	s.setActivityState(st)
	return st, counted, nil
}

// ActivityExpire drops the activity of the days before ActivityFrom(now),
// one range, and returns how many keys went.
func (s *Store) ActivityExpire(now time.Time) (deleted int, err error) {
	end := stats.ActivityDayStart(stats.ActivityFrom(now))
	s.mu.Lock()
	defer s.mu.Unlock()
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: []byte{stats.PrefixActivity}, UpperBound: end})
	if err != nil {
		return 0, err
	}
	for ok := it.First(); ok; ok = it.Next() {
		deleted++
	}
	if err := it.Close(); err != nil {
		return 0, err
	}
	if deleted == 0 {
		return 0, nil
	}
	// A crash before the next sync only leaves the keys for the next pass.
	return deleted, s.db.DeleteRange([]byte{stats.PrefixActivity}, end, pebble.NoSync)
}

// ActivityDay is one UTC day of activity summed over some entities
// (stats.Activity* fields).
type ActivityDay struct {
	Day    killmail.Day
	Values []int64
}

// Activity sums the days from from to to (both included) of the entities of
// one kind (stats.Character ... stats.ShipType), oldest first, leaving out
// the days without data.
func (s *Store) Activity(kind byte, ids []int64, from, to killmail.Day) ([]ActivityDay, error) {
	var out []ActivityDay
	for t := from.Time(); killmail.DayOf(t) <= to; t = t.AddDate(0, 0, 1) {
		day := killmail.DayOf(t)
		sum := make([]int64, stats.ActivityLen)
		any := false
		for _, id := range ids {
			v, closer, err := s.db.Get(stats.ActivityKey(day, kind, id))
			if errors.Is(err, pebble.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			vals, err := stats.Decode(v, stats.ActivityLen)
			closer.Close()
			if err != nil {
				return nil, fmt.Errorf("activity %s: %w", day, err)
			}
			for i, x := range vals {
				if x != 0 {
					any = true
				}
				sum[i] += x
			}
		}
		if any {
			out = append(out, ActivityDay{Day: day, Values: sum})
		}
	}
	return out, nil
}
