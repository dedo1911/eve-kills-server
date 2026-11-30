package store

import (
	"bytes"
	"container/heap"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// The participant index lists, for every character, corporation and
// alliance, the killmails it was on, as the victim (a loss) or among the
// attackers (a kill):
//
//	i <kind:1> <entity:4> <role:1> <day:4> <id:8>    empty value
//	m index                                          <version:1> <done:1> <after:8>
//
// Under one entity and role the keys sort by day, then by ID: a period is
// one range, and reading it from the end gives the newest killmails first.
// The entries go in the batch that stores the killmail. The victim and the
// attackers of a killmail never change, so a newer copy writes the same
// keys and nothing is ever removed.
//
// Killmails stored before the index existed are indexed by IndexBackfill,
// which walks the records in ID order from the position kept in m index.
// Measured on two days of 2025 and 2026, the index takes about 63 bytes a
// killmail, a fifth of the record.

// Kind is the kind of entity the index lists.
type Kind byte

const (
	Character   Kind = 1
	Corporation Kind = 2
	Alliance    Kind = 3
)

// Role is how an entity was on a killmail.
type Role byte

const (
	// Kill is among the attackers.
	Kill Role = 1
	// Loss is the victim.
	Loss Role = 2
)

const prefixIndex = 'i'

// indexVersion is the layout of the index. Open drops an index written
// with another one, and IndexBackfill builds it again.
const indexVersion = 1

var keyIndex = []byte("m index")

// IndexState is how far IndexBackfill has got.
type IndexState struct {
	// Done is set once every killmail stored before the index existed is
	// in it.
	Done bool
	// After is the last killmail ID IndexBackfill has indexed.
	After int64
}

// walkedIndex is an index built by the write that stores a killmail and,
// for the killmails stored before it existed, by a backfill that walks the
// records in ID order: the participant index here, the search index in
// search.go. Its state key holds <version:1> <done:1> <after:8>.
type walkedIndex struct {
	prefix  byte
	key     []byte
	version byte
	done    *atomic.Bool
	add     func(b *pebble.Batch, id int64, day killmail.Day, p killmail.Parties)
}

func (s *Store) participantIndex() walkedIndex {
	return walkedIndex{prefix: prefixIndex, key: keyIndex, version: indexVersion, done: &s.indexDone, add: addIndex}
}

// openIndex starts the index over when there is none or it has another
// layout. Called by Open, before any write.
func (s *Store) openIndex() error { return s.openWalked(s.participantIndex()) }

// openWalked starts an index over when there is none or it has another
// layout: its keys are dropped and its backfill starts from the first
// killmail.
func (s *Store) openWalked(x walkedIndex) error {
	v, closer, err := s.db.Get(x.key)
	switch {
	case err == nil:
		current := len(v) == 10 && v[0] == x.version
		done := current && v[1] == 1
		closer.Close()
		if current {
			x.done.Store(done)
			return nil
		}
	case !errors.Is(err, pebble.ErrNotFound):
		return err
	}
	b := s.db.NewBatch()
	defer b.Close()
	if err := b.DeleteRange([]byte{x.prefix}, []byte{x.prefix + 1}, nil); err != nil {
		return err
	}
	b.Set(x.key, x.value(IndexState{}), nil)
	return b.Commit(pebble.Sync)
}

func (x walkedIndex) value(st IndexState) []byte {
	v := make([]byte, 10)
	v[0] = x.version
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint64(v[2:], uint64(st.After))
	return v
}

// IndexState returns how far IndexBackfill has got.
func (s *Store) IndexState() (IndexState, error) { return s.walkState(s.participantIndex()) }

func (s *Store) walkState(x walkedIndex) (IndexState, error) {
	v, closer, err := s.db.Get(x.key)
	if errors.Is(err, pebble.ErrNotFound) {
		return IndexState{}, nil
	}
	if err != nil {
		return IndexState{}, err
	}
	defer closer.Close()
	if len(v) != 10 {
		return IndexState{}, fmt.Errorf("store: bad state in %q", x.key)
	}
	return IndexState{Done: v[1] == 1, After: int64(binary.BigEndian.Uint64(v[2:]))}, nil
}

// IndexComplete reports whether every stored killmail is in the index.
func (s *Store) IndexComplete() bool { return s.indexDone.Load() }

// IndexBackfill indexes up to n stored killmails after the position the
// last call left, and moves the position past them. Once no killmail is
// left it sets Done. Killmails stored meanwhile are indexed by the write
// that stores them, so one walk to the end covers everything.
func (s *Store) IndexBackfill(n int) (st IndexState, indexed int, err error) {
	return s.walkBackfill(s.participantIndex(), n)
}

func (s *Store) walkBackfill(x walkedIndex, n int) (st IndexState, indexed int, err error) {
	st, err = s.walkState(x)
	if err != nil || st.Done {
		return st, 0, err
	}
	it, err := s.db.NewIter(prefixBounds([]byte{prefixKillmail}))
	if err != nil {
		return st, 0, err
	}
	b := s.db.NewBatch()
	defer b.Close()
	ok := it.SeekGE(killmailKey(st.After + 1))
	for ; ok && indexed < n; ok = it.Next() {
		k := it.Key()
		if len(k) != 9 {
			continue
		}
		id := int64(binary.BigEndian.Uint64(k[1:]))
		rec, _, err := decodeRecord(it.Value())
		if err != nil {
			it.Close()
			return st, indexed, fmt.Errorf("killmail %d: %w", id, err)
		}
		if p, err := killmail.ReadParties(rec); err != nil {
			s.log.Warn("index: unreadable killmail", "killmail_id", id, "err", err)
		} else {
			x.add(b, id, killmail.DayOf(p.Time), p)
		}
		st.After = id
		indexed++
	}
	if err := it.Close(); err != nil {
		return st, indexed, err
	}
	st.Done = !ok
	b.Set(x.key, x.value(st), nil)
	// A lost batch is indexed again; only the end needs to be durable.
	opt := pebble.NoSync
	if st.Done {
		opt = pebble.Sync
	}
	if err := b.Commit(opt); err != nil {
		return st, indexed, err
	}
	if st.Done {
		x.done.Store(true)
	}
	return st, indexed, nil
}

// LastID returns the highest killmail ID stored, 0 when there is none.
func (s *Store) LastID() (int64, error) {
	it, err := s.db.NewIter(prefixBounds([]byte{prefixKillmail}))
	if err != nil {
		return 0, err
	}
	var id int64
	if it.Last() && len(it.Key()) == 9 {
		id = int64(binary.BigEndian.Uint64(it.Key()[1:]))
	}
	return id, it.Close()
}

// index adds the entries of a killmail being stored to b, in the
// participant index and in the search index. A killmail that cannot be
// read is stored without them.
func (s *Store) index(b *pebble.Batch, km Killmail) {
	p, err := killmail.ReadParties(km.Record)
	if err != nil {
		s.log.Warn("index: unreadable killmail", "killmail_id", km.ID, "err", err)
		return
	}
	addIndex(b, km.ID, km.Day, p)
	addSearchIndex(b, km.ID, km.Day, p)
}

// addIndex adds the entries of one killmail to b, each once.
func addIndex(b *pebble.Batch, id int64, day killmail.Day, p killmail.Parties) {
	type entry struct {
		kind   Kind
		entity int64
		role   Role
	}
	seen := make(map[entry]struct{}, 3+3*len(p.Attackers))
	var key [19]byte
	add := func(kind Kind, entity int64, role Role) {
		if entity <= 0 || entity > math.MaxUint32 {
			return
		}
		e := entry{kind, entity, role}
		if _, ok := seen[e]; ok {
			return
		}
		seen[e] = struct{}{}
		putIndexKey(key[:], kind, entity, role, day, id)
		b.Set(key[:], nil, nil)
	}
	party := func(q killmail.Party, role Role) {
		add(Character, q.Character, role)
		add(Corporation, q.Corporation, role)
		add(Alliance, q.Alliance, role)
	}
	party(p.Victim, Loss)
	for _, a := range p.Attackers {
		party(a, Kill)
	}
}

func putIndexKey(k []byte, kind Kind, entity int64, role Role, day killmail.Day, id int64) {
	putKey(k, prefixIndex, kind, entity, role, day, id)
}

// putKey writes a 19-byte key of the participant or the search index.
func putKey(k []byte, prefix byte, kind Kind, entity int64, role Role, day killmail.Day, id int64) {
	k[0] = prefix
	k[1] = byte(kind)
	binary.BigEndian.PutUint32(k[2:], uint32(entity))
	k[6] = byte(role)
	binary.BigEndian.PutUint32(k[7:], uint32(day))
	binary.BigEndian.PutUint64(k[11:], uint64(id))
}

// Ref is a killmail in the index: its day and ID, the order of the index.
type Ref struct {
	Day killmail.Day
	ID  int64
}

func (r Ref) less(o Ref) bool { return r.Day < o.Day || r.Day == o.Day && r.ID < o.ID }

// RefOf returns the index position of a stored killmail.
func (s *Store) RefOf(id int64) (ref Ref, ok bool, err error) {
	err = s.withRecord(id, func(rec []byte) error {
		info, err := killmail.Inspect(rec)
		if err != nil {
			return err
		}
		ref, ok = Ref{Day: info.Day, ID: id}, true
		return nil
	})
	return ref, ok, err
}

// IndexQuery selects killmails of one kind of entity.
type IndexQuery struct {
	Kind Kind
	IDs  []int64
	// Roles to include; none is both.
	Roles []Role
	// From and To bound the day of the killmail, both included; zero is
	// no bound.
	From, To killmail.Day
	// Before, when set, keeps only the killmails before it in the order of
	// the index: the next page of a scan.
	Before *Ref
}

// indexRange is the keys of one entity and role over a period, or with
// day set a period of the day index (d <day:4> <id:8>).
type indexRange struct {
	entity int64
	role   Role
	day    bool
	lo, hi []byte
}

// ref reads the position of a key of the range.
func (r indexRange) ref(k []byte) Ref {
	if r.day {
		return Ref{Day: killmail.Day(binary.BigEndian.Uint32(k[1:])), ID: int64(binary.BigEndian.Uint64(k[5:]))}
	}
	return refOf(k)
}

// keyAt returns the key of the range at a position.
func (r indexRange) keyAt(ref Ref) []byte {
	if r.day {
		return dayKey(ref.Day, ref.ID)
	}
	k := make([]byte, 19)
	copy(k, r.lo[:7])
	binary.BigEndian.PutUint32(k[7:], uint32(ref.Day))
	binary.BigEndian.PutUint64(k[11:], uint64(ref.ID))
	return k
}

func (q IndexQuery) ranges() []indexRange {
	roles := q.Roles
	if len(roles) == 0 {
		roles = []Role{Kill, Loss}
	}
	return keyRanges(prefixIndex, q.Kind, q.IDs, roles, q.From, q.To, q.Before)
}

// keyRanges returns a range of the participant or the search index for
// each ID and role, over the days from and to (both included, zero is no
// bound) and before the position before when it is set.
func keyRanges(prefix byte, kind Kind, ids []int64, roles []Role, from, to killmail.Day, before *Ref) []indexRange {
	var out []indexRange
	seen := map[int64]bool{}
	key := func(id int64, role Role, day killmail.Day, kid int64) []byte {
		k := make([]byte, 19)
		putKey(k, prefix, kind, id, role, day, kid)
		return k
	}
	for _, id := range ids {
		if id <= 0 || id > math.MaxUint32 || seen[id] {
			continue
		}
		seen[id] = true
		for _, role := range roles {
			r := indexRange{entity: id, role: role, lo: key(id, role, from, 0)}
			if to != 0 && to < math.MaxUint32 {
				r.hi = key(id, role, to+1, 0)
			} else {
				r.hi = prefixBounds(r.lo[:7]).UpperBound
			}
			if before != nil {
				if b := key(id, role, before.Day, before.ID); bytes.Compare(b, r.hi) < 0 {
					r.hi = b
				}
			}
			out = append(out, r)
		}
	}
	return out
}

// ScanIndex calls fn for up to limit killmails the query selects, newest
// first, each once. The record passed to fn is valid only during the call.
func (s *Store) ScanIndex(q IndexQuery, limit int, fn func(ref Ref, rec []byte) error) error {
	n := 0
	var last Ref
	return s.mergeIndex(q.ranges(), true, func(ref Ref, _ int) (bool, error) {
		if n > 0 && ref == last {
			return true, nil
		}
		if n >= limit {
			return false, nil
		}
		last = ref
		n++
		return true, s.withRecord(ref.ID, func(rec []byte) error { return fn(ref, rec) })
	})
}

// Tally counts kills and losses.
type Tally struct {
	Kills  int64 `json:"kills"`
	Losses int64 `json:"losses"`
}

// CountIndex counts the killmails the query selects, for each entity and
// in total. In the total a killmail counts once however many of the
// entities were on it; one where they were on both sides is a kill and a
// loss.
func (s *Store) CountIndex(q IndexQuery) (per map[int64]Tally, total Tally, err error) {
	ranges := q.ranges()
	per = map[int64]Tally{}
	for _, r := range ranges {
		per[r.entity] = Tally{}
	}
	var last Ref
	started, kill, loss := false, false, false
	err = s.mergeIndex(ranges, false, func(ref Ref, src int) (bool, error) {
		if !started || ref != last {
			started, last, kill, loss = true, ref, false, false
		}
		r := ranges[src]
		t := per[r.entity]
		if r.role == Kill {
			t.Kills++
			if !kill {
				total.Kills++
				kill = true
			}
		} else {
			t.Losses++
			if !loss {
				total.Losses++
				loss = true
			}
		}
		per[r.entity] = t
		return true, nil
	})
	return per, total, err
}

// mergeIndex walks the ranges together in the order of the index, newest
// first when reverse is set, and calls fn for every entry: a killmail on
// several ranges comes once per range, one after the other. src is the
// position of the entry's range. fn returns false to stop.
func (s *Store) mergeIndex(ranges []indexRange, reverse bool, fn func(ref Ref, src int) (bool, error)) error {
	h := &cursors{reverse: reverse}
	defer func() {
		for _, c := range h.c {
			c.it.Close()
		}
	}()
	for i, r := range ranges {
		it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: r.lo, UpperBound: r.hi})
		if err != nil {
			return err
		}
		var ok bool
		if reverse {
			ok = it.Last()
		} else {
			ok = it.First()
		}
		if !ok {
			if err := it.Close(); err != nil {
				return err
			}
			continue
		}
		h.c = append(h.c, &cursor{it: it, ref: refOf(it.Key()), src: i})
	}
	heap.Init(h)
	for h.Len() > 0 {
		c := h.c[0]
		more, err := fn(c.ref, c.src)
		if err != nil || !more {
			return err
		}
		var ok bool
		if reverse {
			ok = c.it.Prev()
		} else {
			ok = c.it.Next()
		}
		if ok {
			c.ref = refOf(c.it.Key())
			heap.Fix(h, 0)
			continue
		}
		heap.Pop(h)
		if err := c.it.Close(); err != nil {
			return err
		}
	}
	return nil
}

func refOf(k []byte) Ref {
	return Ref{Day: killmail.Day(binary.BigEndian.Uint32(k[7:])), ID: int64(binary.BigEndian.Uint64(k[11:]))}
}

type cursor struct {
	it  *pebble.Iterator
	ref Ref
	src int
}

// cursors is a heap of iterators by their current entry: the smallest on
// top, or the largest when reverse is set. Ties go to the earlier range.
type cursors struct {
	c       []*cursor
	reverse bool
}

func (h *cursors) Len() int { return len(h.c) }
func (h *cursors) Less(i, j int) bool {
	a, b := h.c[i], h.c[j]
	if a.ref == b.ref {
		return a.src < b.src
	}
	if h.reverse {
		return b.ref.less(a.ref)
	}
	return a.ref.less(b.ref)
}
func (h *cursors) Swap(i, j int) { h.c[i], h.c[j] = h.c[j], h.c[i] }
func (h *cursors) Push(x any)    { h.c = append(h.c, x.(*cursor)) }
func (h *cursors) Pop() any {
	old := h.c
	c := old[len(old)-1]
	h.c = old[:len(old)-1]
	return c
}
