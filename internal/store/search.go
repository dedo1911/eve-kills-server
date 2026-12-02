package store

import (
	"bytes"
	"container/heap"
	"math"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// The search index lists, for every solar system and ship type, the
// killmails it was on, in the layout of the participant index:
//
//	g <kind:1> <id:4> <role:1> <day:4> <id:8>    empty value
//	m search-index                               <version:1> <done:1> <after:8>
//
// kind is System (role 0) or ShipType, with role Loss for the victim's ship
// and Kill for a ship one of the attackers flew, once per killmail however
// many flew it. It has its own prefix and its own state, so a new
// indexVersion, which drops the i keys, leaves it alone, and the other way
// round. The entries go in the batch that stores the killmail, with those
// of the participant index (index.go). The system and the ships of a
// killmail never change: PutComputed rewrites only values and writes no
// entries, and a newer copy writes the same keys.
//
// Killmails stored before the search index existed are indexed by
// SearchIndexBackfill, the same walk as IndexBackfill with its own
// position.

const (
	// System is a solar system, in the search index.
	System Kind = 4
	// ShipType is a ship type, in the search index: Loss is the victim's
	// ship, Kill one an attacker flew.
	ShipType Kind = 5
)

const prefixSearch = 'g'

// searchIndexVersion is the layout of the search index. Open drops a
// search index written with another one, and SearchIndexBackfill builds it
// again.
const searchIndexVersion = 1

var keySearch = []byte("m search-index")

func (s *Store) searchIndex() walkedIndex {
	return walkedIndex{prefix: prefixSearch, key: keySearch, version: searchIndexVersion, done: &s.searchDone, add: addSearchIndex}
}

// openSearchIndex starts the search index over when there is none or it
// has another layout. Called by Open, before any write.
func (s *Store) openSearchIndex() error { return s.openWalked(s.searchIndex()) }

// SearchIndexState returns how far SearchIndexBackfill has got.
func (s *Store) SearchIndexState() (IndexState, error) { return s.walkState(s.searchIndex()) }

// SearchIndexComplete reports whether every stored killmail is in the
// search index.
func (s *Store) SearchIndexComplete() bool { return s.searchDone.Load() }

// SearchIndexBackfill puts up to n stored killmails after the position the
// last call left into the search index, like IndexBackfill.
func (s *Store) SearchIndexBackfill(n int) (st IndexState, indexed int, err error) {
	return s.walkBackfill(s.searchIndex(), n)
}

// addSearchIndex adds the search index entries of one killmail to b, each
// once.
func addSearchIndex(b *pebble.Batch, id int64, day killmail.Day, p killmail.Parties) {
	var key [19]byte
	add := func(kind Kind, entity int64, role Role) {
		if entity <= 0 || entity > math.MaxUint32 {
			return
		}
		putKey(key[:], prefixSearch, kind, entity, role, day, id)
		b.Set(key[:], nil, nil)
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
}

// SearchSet is one set of conditions of a search. A killmail matches it
// when it is in every dimension given (systems, ships, characters,
// corporations, alliances), on any of the IDs of each, within the days
// from From to To, and Accept, when set, takes its record. A set without
// any dimension takes every killmail of the days, from the day index.
type SearchSet struct {
	Systems []int64
	Ships   []int64
	// ShipRoles: Loss is the victim's ship, Kill an attacker's; none is
	// both.
	ShipRoles []Role
	// Characters, Corporations and Alliances are one dimension each.
	Characters, Corporations, Alliances []int64
	// Sides picks the role of the characters, corporations and alliances:
	// Kill among the attackers, Loss the victim; none is both.
	Sides []Role
	// From and To bound the day, both included; zero is no bound.
	From, To killmail.Day
	// Accept, when set, checks what the index cannot: exact times,
	// values, flags.
	Accept func(rec []byte) bool
	// MinValue and MaxValue, when set, bound zkb.totalValue, both
	// included, as Accept must check too: a search by value reads only
	// that part of the value index.
	MinValue, MaxValue *float64
}

// SearchQuery is a search: the killmails matching any of the sets.
type SearchQuery struct {
	Sets []SearchSet
	// Before, when set, keeps only the killmails before it in the order of
	// the index: the next page.
	Before *Ref
}

// SearchRanges returns how many index ranges, each an open iterator, the
// query reads.
func (q SearchQuery) SearchRanges() int {
	n := 0
	for _, set := range q.Sets {
		for _, d := range set.dimensions(q.Before) {
			n += len(d)
		}
	}
	return n
}

func (set SearchSet) dimensions(before *Ref) [][]indexRange {
	both := func(roles []Role) []Role {
		if len(roles) == 0 {
			return []Role{Kill, Loss}
		}
		return roles
	}
	var dims [][]indexRange
	add := func(prefix byte, kind Kind, ids []int64, roles []Role) {
		if len(ids) > 0 {
			dims = append(dims, keyRanges(prefix, kind, ids, roles, set.From, set.To, before))
		}
	}
	add(prefixSearch, System, set.Systems, []Role{0})
	add(prefixSearch, ShipType, set.Ships, both(set.ShipRoles))
	add(prefixIndex, Character, set.Characters, both(set.Sides))
	add(prefixIndex, Corporation, set.Corporations, both(set.Sides))
	add(prefixIndex, Alliance, set.Alliances, both(set.Sides))
	if len(dims) == 0 {
		r := indexRange{day: true, lo: dayKey(set.From, 0)}
		if set.To != 0 && set.To < math.MaxUint32 {
			r.hi = dayKey(set.To+1, 0)
		} else {
			r.hi = prefixBounds([]byte{prefixDay}).UpperBound
		}
		if before != nil {
			if b := dayKey(before.Day, before.ID); bytes.Compare(b, r.hi) < 0 {
				r.hi = b
			}
		}
		dims = append(dims, []indexRange{r})
	}
	return dims
}

// SearchResult is where a search stopped.
type SearchResult struct {
	// More is set when the search stopped before the end: at the limit,
	// or once it had examined maxExamined entries. Next is then the last
	// killmail it decided on, to pass as Before for the rest.
	More bool
	Next Ref
	// Examined counts the index entries and records read.
	Examined int
}

// Search calls fn for up to limit killmails the query selects, newest
// first, each once however many ranges and sets select it. The dimensions
// of a set are intersected on the index alone, jumping each range past
// the positions another dimension lacks; records are read only for the
// killmails every dimension of a set has. It stops early, with More set,
// once it has examined about maxExamined index entries and records,
// always past at least one position, so that paging with Next moves on
// even when no killmail matches. The record passed to fn is valid only
// during the call.
func (s *Store) Search(q SearchQuery, limit, maxExamined int, fn func(ref Ref, rec []byte) error) (res SearchResult, err error) {
	n := &res.Examined
	var sets []*searchSet
	defer func() {
		for _, set := range sets {
			set.close()
		}
	}()
	for _, qs := range q.Sets {
		set := &searchSet{accept: qs.Accept}
		sets = append(sets, set)
		for _, ranges := range qs.dimensions(q.Before) {
			d, err := s.openDimension(ranges, n)
			if err != nil {
				return res, err
			}
			set.dims = append(set.dims, d)
		}
		if err := set.next(maxExamined, n); err != nil {
			return res, err
		}
	}
	emitted := 0
	for {
		// The newest position left: a killmail some set has on every
		// dimension, or the place where a set ran out of budget. On a tie
		// the killmail goes first: the set that stopped has decided on
		// everything from its place on, the killmail included.
		var best Ref
		found, stop := false, false
		for _, set := range sets {
			var r Ref
			switch {
			case set.has:
				r = set.cand
			case set.stopped:
				r = set.settled
			default:
				continue
			}
			if !found || best.less(r) || r == best && stop && set.has {
				best, found, stop = r, true, !set.has
			}
		}
		if !found {
			return res, nil
		}
		if stop {
			res.More, res.Next = true, best
			return res, nil
		}
		*n++
		accepted := false
		err := s.withRecord(best.ID, func(rec []byte) error {
			for _, set := range sets {
				if set.has && set.cand == best && (set.accept == nil || set.accept(rec)) {
					accepted = true
					return fn(best, rec)
				}
			}
			return nil
		})
		if err != nil {
			return res, err
		}
		if accepted {
			emitted++
			if emitted >= limit {
				res.More, res.Next = true, best
				return res, nil
			}
		}
		for _, set := range sets {
			if !set.has || set.cand != best {
				continue
			}
			set.has, set.settled, set.hasSettled = false, best, true
			for _, d := range set.dims {
				if err := d.skip(best, n); err != nil {
					return res, err
				}
			}
			if err := set.next(maxExamined, n); err != nil {
				return res, err
			}
		}
	}
}

// searchSet walks the killmails one set of conditions selects, newest
// first, by leapfrogging its dimensions. Every position above the newest
// entry left in some dimension has been decided on: either it was a
// candidate, or a dimension lacks it.
type searchSet struct {
	dims   []*dimension
	accept func(rec []byte) bool
	// cand, when has is set, is on every dimension.
	cand Ref
	has  bool
	// Every position from settled on is decided, once hasSettled is set.
	settled    Ref
	hasSettled bool
	// stopped is set when the budget ran out, done when a dimension did.
	stopped, done bool
}

// next finds the next candidate, or stops at a settled position once n
// reaches budget. Until a position is settled it goes on, so every set
// moves at least one position a page.
func (q *searchSet) next(budget int, n *int) error {
	for {
		if *n >= budget && q.hasSettled {
			q.stopped = true
			return nil
		}
		var t Ref
		for i, d := range q.dims {
			r, ok := d.top()
			if !ok {
				q.done = true
				return nil
			}
			if i == 0 || r.less(t) {
				t = r
			}
		}
		if q.all(t) {
			q.cand, q.has = t, true
			return nil
		}
		for _, d := range q.dims {
			if r, _ := d.top(); t.less(r) {
				if err := d.seek(t, n); err != nil {
					return err
				}
			}
		}
		// t is the newest entry of one dimension and the others are now at
		// or before it: unless they all have it, one lacks it, and t is
		// decided too.
		if !q.all(t) {
			q.settled, q.hasSettled = t, true
		}
	}
}

func (q *searchSet) all(t Ref) bool {
	for _, d := range q.dims {
		if r, ok := d.top(); !ok || r != t {
			return false
		}
	}
	return true
}

func (q *searchSet) close() {
	for _, d := range q.dims {
		d.close()
	}
}

// dimension is one condition of a set: the killmails on any of its ranges,
// newest first.
type dimension struct {
	ranges []indexRange
	h      cursors
}

func (s *Store) openDimension(ranges []indexRange, n *int) (*dimension, error) {
	d := &dimension{ranges: ranges, h: cursors{reverse: true}}
	for i, r := range ranges {
		it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: r.lo, UpperBound: r.hi})
		if err != nil {
			d.close()
			return nil, err
		}
		*n++
		if !it.Last() {
			if err := it.Close(); err != nil {
				d.close()
				return nil, err
			}
			continue
		}
		d.h.c = append(d.h.c, &cursor{it: it, ref: r.ref(it.Key()), src: i})
	}
	heap.Init(&d.h)
	return d, nil
}

// top returns the newest position left.
func (d *dimension) top() (Ref, bool) {
	if len(d.h.c) == 0 {
		return Ref{}, false
	}
	return d.h.c[0].ref, true
}

// skip moves every range at ref past it.
func (d *dimension) skip(ref Ref, n *int) error {
	for len(d.h.c) > 0 && d.h.c[0].ref == ref {
		c := d.h.c[0]
		*n++
		if c.it.Prev() {
			c.ref = d.ranges[c.src].ref(c.it.Key())
			heap.Fix(&d.h, 0)
			continue
		}
		heap.Pop(&d.h)
		if err := c.it.Close(); err != nil {
			return err
		}
	}
	return nil
}

// seek moves every range past t to its newest entry at or before t.
func (d *dimension) seek(t Ref, n *int) error {
	kept := d.h.c[:0]
	var err error
	for _, c := range d.h.c {
		if !t.less(c.ref) {
			kept = append(kept, c)
			continue
		}
		*n++
		if c.it.SeekLT(d.ranges[c.src].keyAt(Ref{Day: t.Day, ID: t.ID + 1})) {
			c.ref = d.ranges[c.src].ref(c.it.Key())
			kept = append(kept, c)
			continue
		}
		if e := c.it.Close(); e != nil && err == nil {
			err = e
		}
	}
	for i := len(kept); i < len(d.h.c); i++ {
		d.h.c[i] = nil
	}
	d.h.c = kept
	heap.Init(&d.h)
	return err
}

func (d *dimension) close() {
	for _, c := range d.h.c {
		c.it.Close()
	}
	d.h.c = nil
}
