package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/intel"
	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// Pilot Intel (package intel has the keys). The killmails of the days kept
// (intel.From on) are counted once each, by the rule of the statistics
// (stats.go) with the position in day order:
//
//	z <id:8>     a killmail stored after the intel backfill's position,
//	             counted when stored; empty value
//	m intel      <version:1> <done:1> <day:4> <after:8>: the backfill's position
//
// A killmail is counted when the backfill is done, when its day and ID are
// at or before the position, or when it has a z mark. A day before
// intel.From is never counted, and the expiry drops the keys of the days
// that fall out. The L values are maxima: a killmail updates them when it
// is counted, and a new copy of it changes neither its time nor its ships.

const prefixIntelCounted = 'z'

// intelVersion is the layout of the intel keys. Open drops intel keys of
// another version and the backfill counts the days kept again.
const intelVersion = 1

var keyIntel = []byte("m intel")

// intelChunk is how many keys one step of the expiry examines under mu.
const intelChunk = 50000

// IntelState is how far the intel backfill has got: every killmail up to
// Day and After (an ID) in day order is counted.
type IntelState struct {
	Done  bool
	Day   killmail.Day
	After int64
}

func (s *Store) openIntel() error {
	v, closer, err := s.db.Get(keyIntel)
	switch {
	case err == nil:
		st, ok := decodeIntelState(v)
		closer.Close()
		if ok {
			s.setIntelState(st)
			return nil
		}
	case !errors.Is(err, pebble.ErrNotFound):
		return err
	}
	b := s.db.NewBatch()
	defer b.Close()
	for _, p := range append([]byte{prefixIntelCounted}, intel.Prefixes...) {
		if err := b.DeleteRange([]byte{p}, []byte{p + 1}, nil); err != nil {
			return err
		}
	}
	b.Set(keyIntel, intelValue(IntelState{}), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	s.setIntelState(IntelState{})
	return nil
}

func decodeIntelState(v []byte) (IntelState, bool) {
	if len(v) != 14 || v[0] != intelVersion {
		return IntelState{}, false
	}
	return IntelState{
		Done:  v[1] == 1,
		Day:   killmail.Day(binary.BigEndian.Uint32(v[2:])),
		After: int64(binary.BigEndian.Uint64(v[6:])),
	}, true
}

func intelValue(st IntelState) []byte {
	v := make([]byte, 14)
	v[0] = intelVersion
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint32(v[2:], uint32(st.Day))
	binary.BigEndian.PutUint64(v[6:], uint64(st.After))
	return v
}

func (s *Store) setIntelState(st IntelState) {
	s.intelDay.Store(uint32(st.Day))
	s.intelAfter.Store(st.After)
	s.intelDone.Store(st.Done)
}

// IntelState returns how far the intel backfill has got.
func (s *Store) IntelState() IntelState {
	return IntelState{Done: s.intelDone.Load(), Day: killmail.Day(s.intelDay.Load()), After: s.intelAfter.Load()}
}

// IntelStored returns how many killmails were counted as they were stored
// since the start; IntelBackfill counts the others.
func (s *Store) IntelStored() int64 { return s.intelStored.Load() }

func intelCountedKey(id int64) []byte {
	k := make([]byte, 9)
	k[0] = prefixIntelCounted
	binary.BigEndian.PutUint64(k[1:], uint64(id))
	return k
}

// intelAhead reports whether a killmail is past the backfill's position.
func (s *Store) intelAhead(day killmail.Day, id int64) bool {
	d := killmail.Day(s.intelDay.Load())
	return day > d || day == d && id > s.intelAfter.Load()
}

// intelCounted reports whether a stored killmail of a kept day is counted.
// Called with mu held.
func (s *Store) intelCounted(day killmail.Day, id int64) (bool, error) {
	if s.intelDone.Load() || !s.intelAhead(day, id) {
		return true, nil
	}
	_, closer, err := s.db.Get(intelCountedKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closer.Close()
	return true, nil
}

// intelWriter counts killmails into one batch. An L value is read before it
// is written, and a read of the database does not see the batch, so the
// values this batch read or wrote are kept here.
type intelWriter struct {
	s       *Store
	b       *pebble.Batch
	from    killmail.Day
	last    map[string]intel.Last
	counted int64
}

func (s *Store) newIntelWriter(b *pebble.Batch) *intelWriter {
	return &intelWriter{s: s, b: b, from: intel.From(time.Now()), last: map[string]intel.Last{}}
}

func (w *intelWriter) parse(id int64, rec []byte) *intel.Killmail {
	k, err := intel.Parse(rec)
	if err != nil {
		w.s.log.Warn("intel: unreadable killmail", "killmail_id", id, "err", err)
		return nil
	}
	return k
}

// add counts a killmail stored for the first time, and marks it when the
// backfill has yet to pass it. Called with mu held.
func (w *intelWriter) add(id int64, rec []byte) error {
	k := w.parse(id, rec)
	if k == nil || k.Day() < w.from {
		return nil
	}
	if err := w.count(id, k); err != nil {
		return err
	}
	if !w.s.intelDone.Load() && w.s.intelAhead(k.Day(), id) {
		w.b.Set(intelCountedKey(id), nil, nil)
	}
	return nil
}

// replace moves a counted killmail from its old copy to its new one: its
// value, and so whether it was cheap, can change. Called with mu held.
func (w *intelWriter) replace(id int64, old, rec []byte) error {
	o := w.parse(id, old)
	k := w.parse(id, rec)
	if o == nil || k == nil || o.Day() < w.from {
		return nil
	}
	ok, err := w.s.intelCounted(o.Day(), id)
	if err != nil || !ok {
		return err
	}
	intel.Contribution(o, -1, w.merge)
	intel.Contribution(k, 1, w.merge)
	return nil
}

func (w *intelWriter) merge(key, value []byte) { w.b.Merge(key, value, nil) }

// count adds a killmail's sums and its ships' last use and loss.
func (w *intelWriter) count(id int64, k *intel.Killmail) error {
	intel.Contribution(k, 1, w.merge)
	w.counted++
	at := k.Time.Unix()
	var err error
	intel.Uses(k, func(char, ship int64, lost bool) {
		if err != nil {
			return
		}
		key := intel.LastKey(char, ship)
		l, ok := w.last[string(key)]
		if !ok {
			if l, err = w.s.readLast(key); err != nil {
				return
			}
		}
		if l.Note(at, id, lost) {
			w.b.Set(key, l.Encode(), nil)
		}
		w.last[string(key)] = l
	})
	return err
}

func (s *Store) readLast(key []byte) (intel.Last, error) {
	v, closer, err := s.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return intel.Last{}, nil
	}
	if err != nil {
		return intel.Last{}, err
	}
	defer closer.Close()
	l, err := intel.DecodeLast(v)
	if err != nil {
		// Written by nothing we know: the next use replaces it.
		return intel.Last{}, nil
	}
	return l, nil
}

// IntelBackfill counts up to n stored killmails of the days kept, in day
// and ID order after the backfill's position, and moves the position past
// them. A killmail with a z mark was counted when stored: the mark goes,
// since the position covers it now. Done is set when none is left.
func (s *Store) IntelBackfill(n int) (st IntelState, counted int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st = s.IntelState()
	if st.Done {
		return st, 0, nil
	}
	b := s.db.NewBatch()
	defer b.Close()
	w := s.newIntelWriter(b)
	start := dayKey(st.Day, st.After+1)
	if st.Day < w.from {
		start = dayKey(w.from, 0)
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
		_, closer, gerr := s.db.Get(intelCountedKey(id))
		switch {
		case gerr == nil:
			closer.Close()
			b.Delete(intelCountedKey(id), nil)
		case errors.Is(gerr, pebble.ErrNotFound):
			rec, _, known, err := s.Get(id)
			if err != nil {
				it.Close()
				return st, counted, err
			}
			if !known {
				break
			}
			if km := w.parse(id, rec); km != nil && km.Day() >= w.from {
				if err := w.count(id, km); err != nil {
					it.Close()
					return st, counted, err
				}
				counted++
			}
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
	b.Set(keyIntel, intelValue(st), nil)
	opt := pebble.NoSync
	if st.Done {
		opt = pebble.Sync
	}
	if err := b.Commit(opt); err != nil {
		return st, counted, err
	}
	s.setIntelState(st)
	return st, counted, nil
}

// IntelExpire drops the intel keys of the days before intel.From(now), and
// the L values whose last use and last loss are both older. It works a
// chunk of keys at a time under mu, so a writer never sees an L value
// dropped between its read and its write.
func (s *Store) IntelExpire(now time.Time) (deleted int, err error) {
	from := intel.From(now)
	cut := from.Time().Unix()
	for _, family := range intel.Prefixes {
		pos := []byte{family}
		for pos != nil {
			var n int
			n, pos, err = s.expireChunk(family, pos, from, cut)
			deleted += n
			if err != nil {
				return deleted, err
			}
		}
	}
	return deleted, nil
}

func (s *Store) expireChunk(family byte, start []byte, from killmail.Day, cut int64) (deleted int, next []byte, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, err := s.db.NewIter(prefixBounds([]byte{family}))
	if err != nil {
		return 0, nil, err
	}
	b := s.db.NewBatch()
	defer b.Close()
	seen := 0
	for ok := it.SeekGE(start); ok; ok = it.Next() {
		if seen == intelChunk {
			next = append([]byte(nil), it.Key()...)
			break
		}
		seen++
		k := it.Key()
		drop := false
		if family == intel.PrefixLast {
			v, verr := it.ValueAndErr()
			if verr != nil {
				it.Close()
				return deleted, nil, verr
			}
			l, derr := intel.DecodeLast(v)
			drop = derr != nil || l.UsedAt < cut && l.LostAt < cut
		} else {
			day, ok := intel.KeyDay(k)
			drop = !ok || day < from
		}
		if drop {
			b.Delete(k, nil)
			deleted++
		}
	}
	if err := it.Close(); err != nil {
		return 0, nil, err
	}
	if deleted > 0 {
		// A crash before the next sync only leaves keys for the next pass.
		if err := b.Commit(pebble.NoSync); err != nil {
			return 0, nil, err
		}
	}
	return deleted, next, nil
}

// IntelShip is a ship type a character flew or lost in a window.
type IntelShip struct {
	Ship, Flown, Lost int64
}

// IntelTarget is a corporation or alliance a character killed in a window.
type IntelTarget struct {
	Kind  byte
	ID    int64
	Kills int64
}

// IntelPilot is what a window holds for a character.
type IntelPilot struct {
	Counts  []int64 // intel.NumCounters
	Ships   []IntelShip
	Targets []IntelTarget // most kills first
	// Last has the last use and loss of the ships in Ships, by ship.
	Last map[int64]intel.Last
}

// Intel sums a character's days from from on.
func (s *Store) Intel(char int64, from killmail.Day) (IntelPilot, error) {
	p := IntelPilot{Counts: make([]int64, intel.NumCounters)}
	scan := func(family byte, fn func(k, v []byte) error) error {
		var lo []byte
		if family == intel.PrefixLast {
			lo = intel.CharPrefix(family, char)
		} else {
			lo = intel.DayStart(family, char, from)
		}
		it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: prefixBounds(intel.CharPrefix(family, char)).UpperBound})
		if err != nil {
			return err
		}
		for it.First(); it.Valid(); it.Next() {
			v, err := it.ValueAndErr()
			if err != nil {
				it.Close()
				return err
			}
			if err := fn(it.Key(), v); err != nil {
				it.Close()
				return fmt.Errorf("intel %d: %w", char, err)
			}
		}
		return it.Close()
	}
	err := scan(intel.PrefixDays, func(k, v []byte) error {
		var err error
		p.Counts, err = intel.Decode(v, p.Counts)
		return err
	})
	if err != nil {
		return p, err
	}
	ships := map[int64]*IntelShip{}
	err = scan(intel.PrefixShips, func(k, v []byte) error {
		if len(k) != 13 {
			return nil
		}
		sums, err := intel.Decode(v, make([]int64, 2))
		if err != nil {
			return err
		}
		id := int64(binary.BigEndian.Uint32(k[9:]))
		sh := ships[id]
		if sh == nil {
			sh = &IntelShip{Ship: id}
			ships[id] = sh
		}
		sh.Flown += sums[0]
		sh.Lost += sums[1]
		return nil
	})
	if err != nil {
		return p, err
	}
	for _, sh := range ships {
		if sh.Flown > 0 || sh.Lost > 0 {
			p.Ships = append(p.Ships, *sh)
		}
	}
	sort.Slice(p.Ships, func(i, j int) bool { return p.Ships[i].Ship < p.Ships[j].Ship })
	targets := map[[2]int64]int64{}
	err = scan(intel.PrefixTargets, func(k, v []byte) error {
		if len(k) != 14 {
			return nil
		}
		sums, err := intel.Decode(v, make([]int64, 1))
		if err != nil {
			return err
		}
		targets[[2]int64{int64(k[9]), int64(binary.BigEndian.Uint32(k[10:]))}] += sums[0]
		return nil
	})
	if err != nil {
		return p, err
	}
	for t, n := range targets {
		if n > 0 {
			p.Targets = append(p.Targets, IntelTarget{Kind: byte(t[0]), ID: t[1], Kills: n})
		}
	}
	sort.Slice(p.Targets, func(i, j int) bool {
		a, b := p.Targets[i], p.Targets[j]
		if a.Kills != b.Kills {
			return a.Kills > b.Kills
		}
		return a.ID < b.ID
	})
	if len(p.Ships) == 0 {
		return p, nil
	}
	p.Last = map[int64]intel.Last{}
	err = scan(intel.PrefixLast, func(k, v []byte) error {
		if len(k) != 9 {
			return nil
		}
		ship := int64(binary.BigEndian.Uint32(k[5:]))
		if _, ok := ships[ship]; !ok {
			return nil
		}
		l, err := intel.DecodeLast(v)
		if err != nil {
			return err
		}
		p.Last[ship] = l
		return nil
	})
	return p, err
}
