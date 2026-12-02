package store

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sort"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// A search by value is answered in one of two ways.
//
// From the value index (valueindex.go): the killmails of each day of the
// window are in the index highest value first, so a page reads the head of
// every day of the window and merges them, about limit + days entries.
// Each set is driven by one dimension the index has, its systems or its
// ships, or by every killmail of the day (W) when it has neither, and the
// other dimensions of the set are checked on the record, with the record
// filters.
//
// By the scan: the killmails the query selects are walked as Search does,
// the value of each is read from its record and the best limit+1 are kept
// in a heap, so its memory is bounded by the page and not by the window;
// every page walks the whole window again, up to maxExamined.
//
// The scan answers when every set is small (an entity with a few thousand
// killmails, read faster from its own index than found among the
// killmails of the days), and as the fallback: while the value index does
// not cover the window yet, or when a page read more than
// valueIndexExamine through the index (a driving dimension much bigger
// than what the set really selects). A small set beside big ones is
// scanned on its own and merged with them.

// ValueRef is a killmail's place in the order by value: highest value
// first, and on equal values highest ID first.
type ValueRef struct {
	Value float64
	ID    int64
}

// below reports whether r comes after o in that order.
func (r ValueRef) below(o ValueRef) bool {
	return r.Value < o.Value || r.Value == o.Value && r.ID < o.ID
}

// How a search by value was answered, ValueResult.Path.
const (
	// PathIndex is the value index.
	PathIndex = "index"
	// PathScan is the scan, every set being small.
	PathScan = "scan"
	// PathBackfill is the scan because the value index does not cover a
	// big set's window yet.
	PathBackfill = "backfill"
	// PathBudget is the scan because the value index read more than
	// valueIndexExamine.
	PathBudget = "budget"
)

// ValuePaths are the values of ValueResult.Path.
var ValuePaths = []string{PathIndex, PathScan, PathBackfill, PathBudget}

// valueIndexExamine is how many index entries and records a page reads
// through the value index before it gives up and scans.
var valueIndexExamine = 100000

// valuePlanned, in tests, overrides whether set i is small.
var valuePlanned func(i int, small bool) bool

// valueCountMax bounds how far a dimension is counted to plan a search.
const valueCountMax = 100000

// ValueResult is what a search by value found.
type ValueResult struct {
	// More is set when killmails below Next are left: Next, the last
	// killmail passed to fn, is the cursor of the next page.
	More bool
	Next ValueRef
	// Truncated is set when the scan stopped at maxExamined before the end
	// of the window. The ranking then covers only the killmails at or after
	// ScannedTo in the order of the index (day, then ID): the newest part.
	// The value index never truncates.
	Truncated bool
	ScannedTo Ref
	// Ranked counts, in the scan, the killmails with a value below the
	// cursor; through the value index, the killmails found.
	Ranked int
	// Examined counts the index entries and records read, planning and an
	// abandoned try through the value index included.
	Examined int
	// Path says how the search was answered: PathIndex, PathScan,
	// PathBackfill or PathBudget.
	Path string
}

// SearchByValue calls fn for up to limit killmails the query selects, by
// zkb.totalValue (RecordValue), highest first, then by ID, highest first.
// A killmail without a value is left out. With after set only the
// killmails below it in that order are kept. q.Before is ignored: the
// cursor is after. The scan reads at most maxExamined index entries and
// records. The record passed to fn is a copy, which the caller may keep.
func (s *Store) SearchByValue(ctx context.Context, q SearchQuery, after *ValueRef, limit, maxExamined int,
	fn func(ref Ref, v float64, rec []byte) error) (res ValueResult, err error) {
	q.Before = nil
	if err := ctx.Err(); err != nil {
		return res, err
	}
	examined := 0
	plans, err := s.valuePlans(q, limit, &examined)
	if err != nil {
		return res, err
	}
	path := PathScan
	for _, p := range plans {
		if p.small {
			continue
		}
		path = PathIndex
		if !s.ValueIndexCovers(p.set.From) {
			path = PathBackfill
			break
		}
	}
	if path == PathIndex {
		es, more, ok, err := s.indexByValue(ctx, plans, after, limit, maxExamined, &examined)
		if err != nil {
			return res, err
		}
		if ok {
			res = ValueResult{More: more, Ranked: len(es), Examined: examined, Path: PathIndex}
			for _, e := range es {
				if err := fn(e.ref, e.Value, e.rec); err != nil {
					return res, err
				}
				res.Next = e.ValueRef
			}
			return res, nil
		}
		path = PathBudget
	}
	res, err = s.scanByValue(ctx, q, after, limit, maxExamined, fn)
	res.Examined += examined
	res.Path = path
	return res, err
}

// valuePlan is how one set of a search by value is read.
type valuePlan struct {
	set SearchSet
	// small sets are scanned.
	small bool
	// drive is the dimension the set is read from in the value index:
	// System or ShipType with ids and roles, or 0 for every killmail of
	// the day.
	drive Kind
	ids   []int64
	roles []Role
	// checks are the set's other dimensions, with valid IDs only, and
	// lookups how many keys they are, 0 when there is none.
	checks  []valueDim
	lookups int
}

// valueDim is one dimension of a set, for planning.
type valueDim struct {
	prefix byte
	kind   Kind
	ids    []int64
	roles  []Role
}

func (set SearchSet) valueDims() []valueDim {
	both := func(roles []Role) []Role {
		if len(roles) == 0 {
			return []Role{Kill, Loss}
		}
		return roles
	}
	var dims []valueDim
	add := func(prefix byte, kind Kind, ids []int64, roles []Role) {
		if len(ids) > 0 {
			dims = append(dims, valueDim{prefix, kind, ids, roles})
		}
	}
	add(prefixSearch, System, set.Systems, []Role{0})
	add(prefixSearch, ShipType, set.Ships, both(set.ShipRoles))
	add(prefixIndex, Character, set.Characters, both(set.Sides))
	add(prefixIndex, Corporation, set.Corporations, both(set.Sides))
	add(prefixIndex, Alliance, set.Alliances, both(set.Sides))
	return dims
}

// valuePlans decides how each set is read. A set's smallest dimension, c
// killmails, is what the scan reads; through the value index the set
// reads its driver, d killmails, until it has found limit+1, about
// (limit+1)·d/c candidates, each a record to read and check, about twice
// the cost of a killmail of the scan. The set is small, and scanned, when
// c² < 2·(limit+1)·d. Dimensions are counted on the index alone, up to
// what the decision needs.
func (s *Store) valuePlans(q SearchQuery, limit int, n *int) ([]valuePlan, error) {
	var plans []valuePlan
	for _, set := range q.Sets {
		p := valuePlan{set: set}
		total := s.windowTotal(set.From, set.To)
		bound := int64(math.Sqrt(2*float64(limit+1)*float64(total))) + 1
		bound = min(max(bound, 1000), valueCountMax)
		c, d := int64(math.MaxInt64), total
		dims := set.valueDims()
		if len(dims) == 0 {
			c = total
		}
		for _, dim := range dims {
			cnt, err := s.countRanges(keyRanges(dim.prefix, dim.kind, dim.ids, dim.roles, set.From, set.To, nil), bound, n)
			if err != nil {
				return nil, err
			}
			c = min(c, cnt)
			if dim.prefix == prefixSearch && cnt < d {
				d, p.drive, p.ids, p.roles = cnt, dim.kind, dim.ids, dim.roles
			}
		}
		p.small = c < bound && float64(c)*float64(c) < 2*float64(limit+1)*float64(d)
		for _, dim := range dims {
			if dim.prefix == prefixSearch && dim.kind == p.drive {
				continue
			}
			var ids []int64
			seen := map[int64]bool{}
			for _, id := range dim.ids {
				if id > 0 && id <= math.MaxUint32 && !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
			dim.ids = ids
			p.checks = append(p.checks, dim)
			p.lookups += max(len(ids)*len(dim.roles), 1)
		}
		if valuePlanned != nil {
			p.small = valuePlanned(len(plans), p.small)
		}
		plans = append(plans, p)
	}
	return plans, nil
}

// windowTotal returns how many killmails are stored on the days from from
// to to, both included, zero being no bound.
func (s *Store) windowTotal(from, to killmail.Day) int64 {
	s.countsMu.RLock()
	defer s.countsMu.RUnlock()
	var n int64
	for day, c := range s.counts {
		if day >= from && (to == 0 || day <= to) {
			n += c
		}
	}
	return n
}

// countRanges counts the entries of the ranges, up to max.
func (s *Store) countRanges(ranges []indexRange, max int64, n *int) (int64, error) {
	var c int64
	for _, r := range ranges {
		it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: r.lo, UpperBound: r.hi})
		if err != nil {
			return c, err
		}
		for ok := it.First(); ok && c < max; ok = it.Next() {
			c++
			*n++
		}
		if err := it.Close(); err != nil {
			return c, err
		}
		if c >= max {
			break
		}
	}
	return c, nil
}

// vrange is one range of the value index a set is driven by: a system or
// a ship type in one role (V), or every killmail (W). Its days share the
// iterator.
type vrange struct {
	it  *pebble.Iterator
	pfx []byte
	// at is the key the iterator is at, nil when unknown.
	at []byte
}

// vhead is the next killmail of one day of a vrange, or of the list a
// small set was scanned into.
type vhead struct {
	sfx valueSuffix
	set int
	r   *vrange
	key []byte
	// list, when set, is the ranking of a small set: checked already.
	list []*valueEntry
	pos  int
}

func (h *vhead) ref() Ref {
	if h.list != nil {
		return h.list[h.pos].ref
	}
	d := len(h.r.pfx)
	return Ref{Day: killmail.Day(binary.BigEndian.Uint32(h.key[d:])), ID: h.sfx.ref().ID}
}

type vheads []*vhead

func (h vheads) Len() int           { return len(h) }
func (h vheads) Less(i, j int) bool { return bytes.Compare(h[i].sfx[:], h[j].sfx[:]) < 0 }
func (h vheads) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *vheads) Push(x any)        { *h = append(*h, x.(*vhead)) }
func (h *vheads) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// valueBounds are where a set's days start in the value index, after the
// cursor and at or below MaxValue, and the lowest ^value MinValue allows.
type valueBounds struct {
	start  valueSuffix
	minInv uint64
}

func boundsOf(set SearchSet, after *ValueRef) (b valueBounds, ok bool) {
	b.minInv = math.MaxUint64
	if after != nil {
		b.start = suffixOf(*after)
		// The first key below the cursor: the next ^id, carrying.
		i := len(b.start) - 1
		for ; i >= 0; i-- {
			b.start[i]++
			if b.start[i] != 0 {
				break
			}
		}
		if i < 0 {
			return b, false
		}
	}
	if set.MaxValue != nil {
		var m valueSuffix
		binary.BigEndian.PutUint64(m[:8], ^orderedValue(*set.MaxValue))
		if bytes.Compare(m[:], b.start[:]) > 0 {
			b.start = m
		}
	}
	if set.MinValue != nil {
		b.minInv = ^orderedValue(*set.MinValue)
	}
	return b, true
}

func (b valueBounds) below(sfx []byte) bool { return binary.BigEndian.Uint64(sfx) > b.minInv }

// indexByValue reads a search through the value index: the small sets by
// the scan, the others from their driving ranges. It returns the page and
// whether more follow, or ok false when it read more than
// valueIndexExamine.
func (s *Store) indexByValue(ctx context.Context, plans []valuePlan, after *ValueRef, limit, maxExamined int, n *int) (page []*valueEntry, more, ok bool, err error) {
	budget := *n + valueIndexExamine
	var ranges []*vrange
	defer func() {
		for _, r := range ranges {
			r.it.Close()
		}
	}()
	h := &vheads{}
	bounds := make([]valueBounds, len(plans))
	for i, p := range plans {
		if p.small {
			var list []*valueEntry
			res, err := s.scanByValue(ctx, SearchQuery{Sets: []SearchSet{p.set}}, after, limit+1, maxExamined,
				func(ref Ref, v float64, rec []byte) error {
					list = append(list, &valueEntry{ValueRef: ValueRef{Value: v, ID: ref.ID}, ref: ref, rec: rec})
					return nil
				})
			// The scan of a small set is not the index's to pay for.
			*n += res.Examined
			budget += res.Examined
			if err != nil || res.Truncated {
				return nil, false, false, err
			}
			if len(list) > 0 {
				*h = append(*h, &vhead{sfx: suffixOf(list[0].ValueRef), set: i, list: list})
			}
			continue
		}
		b, ok := boundsOf(p.set, after)
		if !ok {
			continue
		}
		bounds[i] = b
		var pfxs [][]byte
		if p.drive == 0 {
			pfxs = [][]byte{{prefixValueDay}}
		} else {
			seen := map[int64]bool{}
			for _, id := range p.ids {
				if id <= 0 || id > math.MaxUint32 || seen[id] {
					continue
				}
				seen[id] = true
				for _, role := range p.roles {
					pfx := make([]byte, 7)
					pfx[0], pfx[1] = prefixValue, byte(p.drive)
					binary.BigEndian.PutUint32(pfx[2:], uint32(id))
					pfx[6] = byte(role)
					pfxs = append(pfxs, pfx)
				}
			}
		}
		for _, pfx := range pfxs {
			it, err := s.db.NewIter(prefixBounds(pfx))
			if err != nil {
				return nil, false, false, err
			}
			r := &vrange{it: it, pfx: pfx}
			ranges = append(ranges, r)
			if err := s.valueDays(r, i, p.set, b, h, n); err != nil {
				return nil, false, false, err
			}
			if *n >= budget {
				return nil, false, false, nil
			}
		}
	}
	heap.Init(h)
	var group []*vhead
	calls := 0
	for h.Len() > 0 && len(page) <= limit {
		if *n >= budget {
			return nil, false, false, nil
		}
		if calls++; calls%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, false, err
			}
		}
		// Every head at the same place is the same killmail, from several
		// ranges or sets: decide on it once.
		sfx := (*h)[0].sfx
		group = group[:0]
		for h.Len() > 0 && (*h)[0].sfx == sfx {
			group = append(group, heap.Pop(h).(*vhead))
		}
		e, err := s.valueCandidate(plans, group, sfx.ref(), n)
		if err != nil {
			return nil, false, false, err
		}
		if e != nil {
			page = append(page, e)
		}
		for _, g := range group {
			if s.valueNext(g, bounds[g.set], n) {
				heap.Push(h, g)
			}
		}
	}
	if len(page) > limit {
		return page[:limit], true, true, nil
	}
	return page, false, true, nil
}

// valueDays puts the head of every day of the set's window that range r
// has into h. A day costs one seek, or two when the cursor or MaxValue
// moves its start; a day without any entry costs nothing.
func (s *Store) valueDays(r *vrange, set int, ss SearchSet, b valueBounds, h *vheads, n *int) error {
	d := ss.From
	dp := len(r.pfx)
	var zero valueSuffix
	key := make([]byte, dp+4+len(b.start))
	copy(key, r.pfx)
	copy(key[dp+4:], b.start[:])
	for {
		binary.BigEndian.PutUint32(key[dp:], uint32(d))
		*n++
		if !r.it.SeekGE(key) {
			r.at = nil
			return r.it.Error()
		}
		k := r.it.Key()
		if len(k) != dp+4+len(zero) {
			return nil
		}
		r.at = append(r.at[:0], k...)
		kd := killmail.Day(binary.BigEndian.Uint32(k[dp:]))
		if ss.To != 0 && kd > ss.To {
			return nil
		}
		if kd != d && b.start != zero {
			// The seek went past day d to the start of day kd: seek again
			// with the start applied.
			d = kd
			continue
		}
		if !b.below(k[dp+4:]) {
			hd := &vhead{set: set, r: r, key: append([]byte(nil), k...)}
			copy(hd.sfx[:], k[dp+4:])
			*h = append(*h, hd)
		}
		d = kd + 1
	}
}

// valueNext moves a head to the next killmail of its day, and reports
// whether there is one within the bounds.
func (s *Store) valueNext(g *vhead, b valueBounds, n *int) bool {
	if g.list != nil {
		g.pos++
		if g.pos >= len(g.list) {
			return false
		}
		g.sfx = suffixOf(g.list[g.pos].ValueRef)
		return true
	}
	r := g.r
	*n++
	var ok bool
	if bytes.Equal(r.at, g.key) {
		ok = r.it.Next()
	} else {
		ok = r.it.SeekGE(append(g.key, 0))
	}
	if !ok {
		r.at = nil
		return false
	}
	k := r.it.Key()
	r.at = append(r.at[:0], k...)
	dp := len(r.pfx) + 4
	if len(k) != len(g.key) || !bytes.Equal(k[:dp], g.key[:dp]) || b.below(k[dp:]) {
		return false
	}
	g.key = append(g.key[:0], k...)
	copy(g.sfx[:], k[dp:])
	return true
}

// valueCandidate decides on a killmail the heads of group are at: it is
// on the page when a small set ranked it, or when a set driven to it has
// it on every other dimension and its record filter takes it. The other
// dimensions are looked up in the participant and search indexes when
// both are complete and the set has few IDs there, else read from the
// record. The record must still have the value of the key.
func (s *Store) valueCandidate(plans []valuePlan, group []*vhead, vr ValueRef, n *int) (*valueEntry, error) {
	for _, g := range group {
		if g.list != nil {
			return g.list[g.pos], nil
		}
	}
	ref := group[0].ref()
	byIndex := s.IndexComplete() && s.SearchIndexComplete()
	sets := make([]int, 0, len(group))
	for _, g := range group {
		plan := plans[g.set]
		if byIndex && plan.lookups > 0 && plan.lookups <= valueLookups {
			ok, err := s.valueLookup(plan, ref, n)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		sets = append(sets, g.set)
	}
	if len(sets) == 0 {
		return nil, nil
	}
	*n++
	var rec []byte
	if err := s.withRecord(vr.ID, func(r []byte) error {
		rec = append([]byte(nil), r...)
		return nil
	}); err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, nil
	}
	if v, ok := RecordValue(rec); !ok || orderedValue(v) != orderedValue(vr.Value) {
		s.log.Warn("value index: entry without its value", "killmail_id", vr.ID)
		return nil, nil
	}
	var p *killmail.Parties
	for _, i := range sets {
		plan := plans[i]
		if plan.lookups > 0 && !(byIndex && plan.lookups <= valueLookups) {
			if p == nil {
				*n++
				q, err := killmail.ReadParties(rec)
				if err != nil {
					return nil, nil
				}
				p = &q
			}
			if !plan.set.has(*p, plan.drive) {
				continue
			}
		}
		if plan.set.Accept == nil || plan.set.Accept(rec) {
			return &valueEntry{ValueRef: vr, ref: ref, rec: rec}, nil
		}
	}
	return nil, nil
}

// valueLookups is how many index keys a candidate may be looked up under,
// at most, before its record is read instead.
const valueLookups = 16

// valueLookup reports whether a killmail is on every dimension of the set
// but its driver, by looking its keys up in the participant and search
// indexes: a point read each, which the bloom filters mostly answer.
func (s *Store) valueLookup(plan valuePlan, ref Ref, n *int) (bool, error) {
	var key [19]byte
	for _, dim := range plan.checks {
		found := false
		for _, id := range dim.ids {
			for _, role := range dim.roles {
				putKey(key[:], dim.prefix, dim.kind, id, role, ref.Day, ref.ID)
				*n++
				_, closer, err := s.db.Get(key[:])
				if err == nil {
					closer.Close()
					found = true
					break
				}
				if !errors.Is(err, pebble.ErrNotFound) {
					return false, err
				}
			}
			if found {
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

// has reports whether a killmail is on every dimension of the set but
// drive, as the participant and search indexes would list it.
func (set SearchSet) has(p killmail.Parties, drive Kind) bool {
	in := func(ids []int64, id int64) bool {
		if id <= 0 || id > math.MaxUint32 {
			return false
		}
		for _, x := range ids {
			if x == id {
				return true
			}
		}
		return false
	}
	roles := func(r []Role) (kill, loss bool) {
		if len(r) == 0 {
			return true, true
		}
		for _, x := range r {
			kill, loss = kill || x == Kill, loss || x == Loss
		}
		return kill, loss
	}
	if drive != System && len(set.Systems) > 0 && !in(set.Systems, p.System) {
		return false
	}
	if drive != ShipType && len(set.Ships) > 0 {
		kill, loss := roles(set.ShipRoles)
		found := loss && in(set.Ships, p.Victim.Ship)
		for _, a := range p.Attackers {
			if found || !kill {
				break
			}
			found = in(set.Ships, a.Ship)
		}
		if !found {
			return false
		}
	}
	kill, loss := roles(set.Sides)
	for _, dim := range []struct {
		ids []int64
		of  func(killmail.Party) int64
	}{
		{set.Characters, func(q killmail.Party) int64 { return q.Character }},
		{set.Corporations, func(q killmail.Party) int64 { return q.Corporation }},
		{set.Alliances, func(q killmail.Party) int64 { return q.Alliance }},
	} {
		if len(dim.ids) == 0 {
			continue
		}
		found := loss && in(dim.ids, dim.of(p.Victim))
		for _, a := range p.Attackers {
			if found || !kill {
				break
			}
			found = in(dim.ids, dim.of(a))
		}
		if !found {
			return false
		}
	}
	return true
}

// scanByValue answers a search by value by walking the window: Search
// with a heap of the best limit+1.
func (s *Store) scanByValue(ctx context.Context, q SearchQuery, after *ValueRef, limit, maxExamined int,
	fn func(ref Ref, v float64, rec []byte) error) (res ValueResult, err error) {
	h := &valueHeap{}
	calls := 0
	sr, err := s.Search(q, math.MaxInt, maxExamined, func(ref Ref, rec []byte) error {
		if calls++; calls%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		v, ok := RecordValue(rec)
		if !ok {
			return nil
		}
		vr := ValueRef{Value: v, ID: ref.ID}
		if after != nil && !vr.below(*after) {
			return nil
		}
		res.Ranked++
		if len(h.e) <= limit {
			heap.Push(h, &valueEntry{ValueRef: vr, ref: ref, rec: append([]byte(nil), rec...)})
			return nil
		}
		// The heap holds limit+1, its root the lowest: a killmail below it
		// is not on this page, nor is it the proof that another page
		// follows.
		if e := h.e[0]; e.below(vr) {
			e.ValueRef, e.ref, e.rec = vr, ref, append(e.rec[:0], rec...)
			heap.Fix(h, 0)
		}
		return nil
	})
	res.Examined = sr.Examined
	if err != nil {
		return res, err
	}
	res.Truncated, res.ScannedTo = sr.More, sr.Next
	es := h.e
	sort.Slice(es, func(i, j int) bool { return es[j].below(es[i].ValueRef) })
	if len(es) > limit {
		res.More = true
		es = es[:limit]
	}
	for _, e := range es {
		if err := fn(e.ref, e.Value, e.rec); err != nil {
			return res, err
		}
		res.Next = e.ValueRef
	}
	return res, nil
}

type valueEntry struct {
	ValueRef
	ref Ref
	rec []byte
}

// valueHeap is a min-heap in the order by value: its root is the killmail
// that would leave the page first.
type valueHeap struct{ e []*valueEntry }

func (h *valueHeap) Len() int           { return len(h.e) }
func (h *valueHeap) Less(i, j int) bool { return h.e[i].below(h.e[j].ValueRef) }
func (h *valueHeap) Swap(i, j int)      { h.e[i], h.e[j] = h.e[j], h.e[i] }
func (h *valueHeap) Push(x any)         { h.e = append(h.e, x.(*valueEntry)) }
func (h *valueHeap) Pop() any {
	x := h.e[len(h.e)-1]
	h.e = h.e[:len(h.e)-1]
	return x
}
