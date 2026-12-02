package store

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// The value index lists the killmails by zkb.totalValue, highest first,
// under each solar system and ship type of the search index and under
// each day:
//
//	V <kind:1> <id:4> <role:1> <day:4> <^value:8> <^id:8>    empty value
//	W <day:4> <^value:8> <^id:8>                             empty value
//	m value-index    <version:1> <done:1> <day:4> <after:8>: the backfill's position
//
// kind and role are those of the search index (search.go): System with
// role 0, ShipType with Loss for the victim's ship and Kill for a ship an
// attacker flew, once per killmail. W holds every killmail with a value.
// ^value is the value's float64 bits in an order-preserving form,
// inverted, and ^id the killmail ID inverted, so a day read forward gives
// the order of the search by value: highest value first, then highest ID.
// The value is kept exact rather than in cents because the cursor of the
// search, before_value, is the exact float64 the scan compares; the key
// gives it back without reading the record.
//
// A killmail without a value (an archived one the value pass has not
// reached) has no entries. The entries go in the batch that stores the
// record: a new one gets them, and a record written again over one with
// another value (the live feed replacing an archived copy or sending a
// killmail again, the value pass rewriting it) loses the old entries and
// gets the new ones. Killmails are never deleted, so neither are their
// entries, but by such a rewrite.
//
// Killmails stored before the value index existed are indexed by
// ValueIndexBackfill, which walks the day index from the newest day back,
// so that the recent days a search asks most are ready first: a window
// whose first day is after the backfill's day is complete.

const (
	prefixValue    = 'V'
	prefixValueDay = 'W'
)

// valueIndexVersion is the layout of the value index. Open drops a value
// index written with another one, and ValueIndexBackfill builds it again.
const valueIndexVersion = 1

var keyValueIndex = []byte("m value-index")

// ValueIndexState is how far ValueIndexBackfill has got: every killmail
// at or after Day and After (an ID) in day order is indexed. Day is 0
// before the first batch.
type ValueIndexState struct {
	Done  bool
	Day   killmail.Day
	After int64
}

func (s *Store) openValueIndex() error {
	v, closer, err := s.db.Get(keyValueIndex)
	switch {
	case err == nil:
		st, ok := decodeValueIndexState(v)
		closer.Close()
		if ok {
			s.setValueIndexState(st)
			return nil
		}
	case !errors.Is(err, pebble.ErrNotFound):
		return err
	}
	// On an empty database every killmail gets its entries as it is
	// stored: there is nothing to walk.
	last, err := s.LastID()
	if err != nil {
		return err
	}
	st := ValueIndexState{Done: last == 0}
	b := s.db.NewBatch()
	defer b.Close()
	for _, p := range []byte{prefixValue, prefixValueDay} {
		if err := b.DeleteRange([]byte{p}, []byte{p + 1}, nil); err != nil {
			return err
		}
	}
	b.Set(keyValueIndex, valueIndexValue(st), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	s.setValueIndexState(st)
	return nil
}

func decodeValueIndexState(v []byte) (ValueIndexState, bool) {
	if len(v) != 14 || v[0] != valueIndexVersion {
		return ValueIndexState{}, false
	}
	return ValueIndexState{
		Done:  v[1] == 1,
		Day:   killmail.Day(binary.BigEndian.Uint32(v[2:])),
		After: int64(binary.BigEndian.Uint64(v[6:])),
	}, true
}

func valueIndexValue(st ValueIndexState) []byte {
	v := make([]byte, 14)
	v[0] = valueIndexVersion
	if st.Done {
		v[1] = 1
	}
	binary.BigEndian.PutUint32(v[2:], uint32(st.Day))
	binary.BigEndian.PutUint64(v[6:], uint64(st.After))
	return v
}

func (s *Store) setValueIndexState(st ValueIndexState) {
	s.valueDay.Store(uint32(st.Day))
	s.valueAfter.Store(st.After)
	s.valueDone.Store(st.Done)
}

// ValueIndexState returns how far ValueIndexBackfill has got.
func (s *Store) ValueIndexState() ValueIndexState {
	return ValueIndexState{Done: s.valueDone.Load(), Day: killmail.Day(s.valueDay.Load()), After: s.valueAfter.Load()}
}

// ValueIndexCovers reports whether every stored killmail of the days from
// from on is in the value index; from 0 is the whole archive.
func (s *Store) ValueIndexCovers(from killmail.Day) bool {
	if s.valueDone.Load() {
		return true
	}
	d := killmail.Day(s.valueDay.Load())
	return d != 0 && from > d
}

// RecordValue reads zkb.totalValue from a stored record, from the end of
// the record where Build puts zkb or from the whole record when that
// fails. ok is false when the record has no value, or one that is not a
// finite number.
func RecordValue(rec []byte) (v float64, ok bool) {
	var z struct {
		TotalValue *float64 `json:"totalValue"`
	}
	if zkb := killmail.ZKBOf(rec); zkb == nil || json.Unmarshal(zkb, &z) != nil {
		var k struct {
			ZKB *struct {
				TotalValue *float64 `json:"totalValue"`
			} `json:"zkb"`
		}
		if json.Unmarshal(rec, &k) != nil || k.ZKB == nil {
			return 0, false
		}
		z.TotalValue = k.ZKB.TotalValue
	}
	if z.TotalValue == nil || math.IsNaN(*z.TotalValue) || math.IsInf(*z.TotalValue, 0) {
		return 0, false
	}
	return *z.TotalValue, true
}

// orderedValue maps a value to a uint64 that sorts as the value does: the
// float64 bits with the sign bit set for a positive number, all bits
// flipped for a negative one. -0 is taken as 0, as the search compares.
func orderedValue(v float64) uint64 {
	if v == 0 {
		v = 0
	}
	b := math.Float64bits(v)
	if b>>63 == 1 {
		return ^b
	}
	return b | 1<<63
}

func valueOfOrdered(o uint64) float64 {
	if o>>63 == 1 {
		return math.Float64frombits(o &^ (1 << 63))
	}
	return math.Float64frombits(^o)
}

// valueSuffix is the end of a value index key: <^value:8> <^id:8>.
type valueSuffix [16]byte

func suffixOf(r ValueRef) valueSuffix {
	var x valueSuffix
	binary.BigEndian.PutUint64(x[:8], ^orderedValue(r.Value))
	binary.BigEndian.PutUint64(x[8:], ^uint64(r.ID))
	return x
}

func (x valueSuffix) ref() ValueRef {
	return ValueRef{
		Value: valueOfOrdered(^binary.BigEndian.Uint64(x[:8])),
		ID:    int64(^binary.BigEndian.Uint64(x[8:])),
	}
}

// valueKeys calls fn with every value index key of a killmail, each once.
func valueKeys(id int64, day killmail.Day, v float64, p killmail.Parties, fn func(k []byte)) {
	x := suffixOf(ValueRef{Value: v, ID: id})
	var key [27]byte
	add := func(kind Kind, entity int64, role Role) {
		if entity <= 0 || entity > math.MaxUint32 {
			return
		}
		key[0] = prefixValue
		key[1] = byte(kind)
		binary.BigEndian.PutUint32(key[2:], uint32(entity))
		key[6] = byte(role)
		binary.BigEndian.PutUint32(key[7:], uint32(day))
		copy(key[11:], x[:])
		fn(key[:])
	}
	add(System, p.System, 0)
	add(ShipType, p.Victim.Ship, Loss)
	seen := make(map[int64]bool, len(p.Attackers))
	for _, a := range p.Attackers {
		if !seen[a.Ship] {
			seen[a.Ship] = true
			add(ShipType, a.Ship, Kill)
		}
	}
	var all [21]byte
	all[0] = prefixValueDay
	binary.BigEndian.PutUint32(all[1:], uint32(day))
	copy(all[5:], x[:])
	fn(all[:])
}

// valueEntries reads what the value index needs from a record: its value,
// its parties and its day. ok is false when it has no value or cannot be
// read.
func (s *Store) valueEntries(id int64, rec []byte) (v float64, p killmail.Parties, day killmail.Day, ok bool) {
	v, ok = RecordValue(rec)
	if !ok {
		return 0, p, 0, false
	}
	p, err := killmail.ReadParties(rec)
	if err != nil {
		s.log.Warn("value index: unreadable killmail", "killmail_id", id, "err", err)
		return 0, p, 0, false
	}
	return v, p, killmail.DayOf(p.Time), true
}

// valueNew adds the value index entries of a record to b. It returns
// whether the record has any.
func (s *Store) valueNew(b *pebble.Batch, id int64, rec []byte) bool {
	v, p, day, ok := s.valueEntries(id, rec)
	if ok {
		valueKeys(id, day, v, p, func(k []byte) { b.Set(k, nil, nil) })
	}
	return ok
}

// valueReplace moves a killmail's entries from its old record to its new
// one when the value changed: the old ones are deleted first, so a key
// both have stays.
func (s *Store) valueReplace(b *pebble.Batch, id int64, old, rec []byte) {
	ov, oldOK := RecordValue(old)
	nv, newOK := RecordValue(rec)
	if oldOK == newOK && (!oldOK || orderedValue(ov) == orderedValue(nv)) {
		return
	}
	if v, p, day, ok := s.valueEntries(id, old); ok {
		valueKeys(id, day, v, p, func(k []byte) { b.Delete(k, nil) })
	}
	s.valueNew(b, id, rec)
}

// ValueIndexBackfill indexes up to n stored killmails before the
// backfill's position, newest day first, and moves the position to the
// last of them; walked counts them, with a value or not. It holds the
// write lock, so that a record rewritten with another value meanwhile
// cannot leave an entry of its old value. Done is set when no killmail is
// left.
func (s *Store) ValueIndexBackfill(n int) (st ValueIndexState, walked int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st = s.ValueIndexState()
	if st.Done {
		return st, 0, nil
	}
	it, err := s.db.NewIter(prefixBounds([]byte{prefixDay}))
	if err != nil {
		return st, 0, err
	}
	b := s.db.NewBatch()
	defer b.Close()
	var ok bool
	if st.Day == 0 {
		ok = it.Last()
	} else {
		ok = it.SeekLT(dayKey(st.Day, st.After))
	}
	for ; ok && walked < n; ok = it.Prev() {
		k := it.Key()
		if len(k) != 13 {
			continue
		}
		day := killmail.Day(binary.BigEndian.Uint32(k[1:5]))
		id := int64(binary.BigEndian.Uint64(k[5:]))
		err := s.withRecord(id, func(rec []byte) error {
			s.valueNew(b, id, rec)
			return nil
		})
		if err != nil {
			it.Close()
			return st, walked, err
		}
		st.Day, st.After = day, id
		walked++
	}
	if err := it.Close(); err != nil {
		return st, walked, err
	}
	st.Done = !ok
	b.Set(keyValueIndex, valueIndexValue(st), nil)
	// A lost batch is indexed again; only the end needs to be durable.
	opt := pebble.NoSync
	if st.Done {
		opt = pebble.Sync
	}
	if err := b.Commit(opt); err != nil {
		return st, walked, err
	}
	s.setValueIndexState(st)
	return st, walked, nil
}
