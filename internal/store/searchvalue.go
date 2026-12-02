package store

import (
	"container/heap"
	"context"
	"math"
	"sort"
)

// No index holds the killmails by value: the value is only in the record.
// SearchByValue walks the killmails a query selects, as Search does, reads
// the value of each from its record and keeps the best limit+1 in a heap,
// so its memory is bounded by the page and not by the window. Every page
// walks the whole window again; the cursor is a place in the order by
// value, not in the index, so it narrows what is kept, not what is read.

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

// ValueResult is what a search by value found.
type ValueResult struct {
	// More is set when killmails below Next are left: Next, the last
	// killmail passed to fn, is the cursor of the next page.
	More bool
	Next ValueRef
	// Truncated is set when the walk stopped at maxExamined before the end
	// of the window. The ranking then covers only the killmails at or after
	// ScannedTo in the order of the index (day, then ID): the newest part.
	Truncated bool
	ScannedTo Ref
	// Ranked counts the killmails with a value below the cursor.
	Ranked int
	// Examined counts the index entries and records read, as in Search.
	Examined int
}

// SearchByValue calls fn for up to limit killmails the query selects, by
// value as value reads it from the record, highest first, then by ID,
// highest first. A killmail for which value returns false (no value, or a
// record filter the query's sets do not have) is left out. With after set
// only the killmails below it in that order are kept. q.Before must be
// nil: the walk always covers the sets' whole window, up to maxExamined
// index entries and records. The record passed to fn is a copy taken
// during the walk, which the caller may keep.
func (s *Store) SearchByValue(ctx context.Context, q SearchQuery, value func(rec []byte) (float64, bool),
	after *ValueRef, limit, maxExamined int, fn func(ref Ref, v float64, rec []byte) error) (res ValueResult, err error) {
	q.Before = nil
	h := &valueHeap{}
	calls := 0
	sr, err := s.Search(q, math.MaxInt, maxExamined, func(ref Ref, rec []byte) error {
		if calls++; calls%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		v, ok := value(rec)
		if !ok || math.IsNaN(v) {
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
