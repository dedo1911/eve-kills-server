package store

import (
	"reflect"
	"testing"
	"time"
)

func markIDs(t *testing.T, s *Store, after int64) []int64 {
	t.Helper()
	marks, err := s.MarkedForPrices(after, 10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, m := range marks {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestPricesEncoding(t *testing.T) {
	in := map[int32]float64{587: 1234.5, 2873: 10.01, 33329: 0.01, 11567: 72_000_000_000.99, 2: 0}
	b, err := EncodePrices(in)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := DecodePrices(b)
	if err != nil {
		t.Fatal(err)
	}
	want := []LinePrice{{2, 0}, {587, 123450}, {2873, 1001}, {11567, 7_200_000_000_099}, {33329, 1}}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("decoded %v", lines)
	}
	js, err := AppendPricesJSON(nil, b)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(js); got != `{"2":0,"587":1234.5,"2873":10.01,"11567":72000000000.99,"33329":0.01}` {
		t.Fatalf("json %s", got)
	}
	// Rounded to the cent like zKillboard.
	b, _ = EncodePrices(map[int32]float64{34: 4.567})
	if js, _ := AppendPricesJSON(nil, b); string(js) != `{"34":4.57}` {
		t.Fatalf("rounding: %s", js)
	}
	// Empty map: a killmail with nothing to price would still round-trip.
	b, _ = EncodePrices(map[int32]float64{})
	if js, err := AppendPricesJSON(nil, b); err != nil || string(js) != `{}` {
		t.Fatalf("empty: %s %v", js, err)
	}
	for _, bad := range []map[int32]float64{{1: -1}, {0: 1}, {5: nan()}} {
		if _, err := EncodePrices(bad); err == nil {
			t.Errorf("%v encoded", bad)
		}
	}
	for _, bad := range [][]byte{nil, {2, 0}, {1, 2, 1, 1}, append(b, 7)} {
		if _, err := DecodePrices(bad); err == nil {
			t.Errorf("%v decoded", bad)
		}
	}
}

func nan() float64 {
	var z float64
	return z / z
}

func pricesOf(t *testing.T, s *Store, id int64) string {
	t.Helper()
	q, ok, err := s.Prices(id)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return ""
	}
	js, err := AppendPricesJSON(nil, q)
	if err != nil {
		t.Fatal(err)
	}
	return string(js)
}

func TestFeedMarksForPrices(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	s.PutLive(km(10, 20261124, `{"totalValue":5}`), 100, 1700000000, 101)
	s.PutLive(km(11, 20261124, `{"totalValue":6}`), 101, 1700000000, 102)
	// Sent again: still one mark.
	s.PutLive(km(10, 20261124, `{"totalValue":5}`), 102, 1700000000, 103)
	// The archive marks nothing: its killmails get prices from the value pass.
	s.PutHistory([]Killmail{km(12, 20261124, `{"hash":"x"}`)})
	if ids := markIDs(t, s, 0); !reflect.DeepEqual(ids, []int64{10, 11}) || s.PricesPending() != 2 {
		t.Fatalf("marked %v, pending %d", ids, s.PricesPending())
	}
	if ids := markIDs(t, s, 10); !reflect.DeepEqual(ids, []int64{11}) {
		t.Fatalf("after 10: %v", ids)
	}
	res, err := s.PutPrices([]Priced{{ID: 10, Prices: map[int32]float64{587: 1}}, {ID: 11}}, nil)
	if err != nil || res != (PricesResult{Written: 1}) {
		t.Fatalf("%+v %v", res, err)
	}
	if s.PricesPending() != 0 {
		t.Fatalf("pending %d", s.PricesPending())
	}
	// A killmail with prices sent again is not marked again.
	s.PutLive(km(10, 20261124, `{"totalValue":7}`), 103, 1700000000, 104)
	s.PutLive(km(13, 20261124, `{"totalValue":7}`), 104, 1700000000, 105)
	if ids := markIDs(t, s, 0); !reflect.DeepEqual(ids, []int64{13}) {
		t.Fatalf("marked %v", ids)
	}
	// The zkb of a live killmail is not touched by its prices.
	if rec, _ := get(t, s, 10); rec != `{"killmail_id":10,"zkb":{"totalValue":7}}` {
		t.Fatalf("record %s", rec)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if s.PricesPending() != 1 || pricesOf(t, s, 10) != `{"587":1}` {
		t.Fatalf("after reopen: pending %d, prices %s", s.PricesPending(), pricesOf(t, s, 10))
	}
}

// TestPricesNoClobber: the first prices written stay, whoever writes later
// (the value pass, the live pricing or the walk).
func TestPricesNoClobber(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	s.PutHistory([]Killmail{km(1, 20200101, `{"hash":"a"}`), km(2, 20200101, `{"hash":"b"}`)})
	s.PutLive(km(3, 20200101, `{"hash":"c","totalValue":5}`), 1, 1, 2)

	// The walk prices 1 first; the value pass then computes it: its record
	// is written, the prices stay.
	if res, _ := s.PutPrices([]Priced{{ID: 1, Prices: map[int32]float64{587: 10}}}, &PricesState{After: 1}); res.Written != 1 {
		t.Fatalf("walk: %+v", res)
	}
	res, err := s.PutComputed([]Computed{
		{ID: 1, Record: []byte(`{"killmail_id":1,"zkb":{"hash":"a","totalValue":11,"computed":true}}`), Prices: map[int32]float64{587: 11}},
		{ID: 2, Record: []byte(`{"killmail_id":2,"zkb":{"hash":"b","totalValue":12,"computed":true}}`), Prices: map[int32]float64{587: 12}},
		// Live: neither its record nor its prices come from the value pass.
		{ID: 3, Record: []byte(`{"killmail_id":3,"zkb":{"hash":"c","totalValue":13,"computed":true}}`), Prices: map[int32]float64{587: 13}},
	}, nil)
	if err != nil || res != (PricesResult{Written: 1, Kept: 1}) {
		t.Fatalf("value pass: %+v %v", res, err)
	}
	if rec, _ := get(t, s, 1); rec != `{"killmail_id":1,"zkb":{"hash":"a","totalValue":11,"computed":true}}` {
		t.Fatalf("record 1: %s", rec)
	}
	if p := pricesOf(t, s, 1); p != `{"587":10}` {
		t.Fatalf("prices 1 clobbered: %s", p)
	}
	if p := pricesOf(t, s, 2); p != `{"587":12}` {
		t.Fatalf("prices 2: %s", p)
	}
	if p := pricesOf(t, s, 3); p != "" {
		t.Fatalf("live killmail priced by the value pass: %s", p)
	}
	// The live pricing writes 3, then the walk reaches it.
	if res, _ := s.PutPrices([]Priced{{ID: 3, Prices: map[int32]float64{587: 14}}}, nil); res.Written != 1 {
		t.Fatalf("live: %+v", res)
	}
	if res, _ := s.PutPrices([]Priced{{ID: 2, Prices: map[int32]float64{587: 99}}, {ID: 3, Prices: map[int32]float64{587: 99}}}, &PricesState{After: 3}); res != (PricesResult{Kept: 2}) {
		t.Fatalf("walk again: %+v", res)
	}
	if p2, p3 := pricesOf(t, s, 2), pricesOf(t, s, 3); p2 != `{"587":12}` || p3 != `{"587":14}` {
		t.Fatalf("clobbered: %s %s", p2, p3)
	}
	if s.PricesPending() != 0 {
		t.Fatalf("pending %d", s.PricesPending())
	}
}

func TestPricesState(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if st, err := s.PricesState(); err != nil || st != (PricesState{}) {
		t.Fatalf("new: %+v %v", st, err)
	}
	s.PutPrices(nil, &PricesState{After: 42})
	s.PutPrices([]Priced{{ID: 42, Prices: map[int32]float64{1: 1}}}, &PricesState{After: 50, Done: true})
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if st, _ := s.PricesState(); st != (PricesState{After: 50, Done: true}) {
		t.Fatalf("after reopen: %+v", st)
	}
	if ok, _ := s.HasPrices(42); !ok {
		t.Fatal("prices lost")
	}
}

// TestPriceRetryMarks: a failed killmail's mark keeps its attempts and next
// try; the value pass writes the record of one whose prices failed, and
// marks it.
func TestPriceRetryMarks(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	s.PutHistory([]Killmail{km(1, 20200101, `{"hash":"a"}`)})
	s.PutLive(km(2, 20200101, `{"totalValue":5}`), 1, 1, 2)
	next := time.Unix(1800000000, 0)
	res, err := s.PutComputed([]Computed{{ID: 1, Record: []byte(`{"killmail_id":1,"zkb":{"hash":"a","totalValue":3,"computed":true}}`),
		PricesRetry: PriceRetry{Attempts: 1, Next: next}}}, nil)
	if err != nil || res != (PricesResult{}) {
		t.Fatalf("%+v %v", res, err)
	}
	if rec, _ := get(t, s, 1); rec != `{"killmail_id":1,"zkb":{"hash":"a","totalValue":3,"computed":true}}` {
		t.Fatalf("record not written: %s", rec)
	}
	s.PutPrices([]Priced{{ID: 2, Retry: PriceRetry{Attempts: 3, Next: next}}}, nil)
	s.Close()
	s = open(t, dir)
	defer s.Close()
	marks, _ := s.MarkedForPrices(0, 10)
	want := []Mark{{1, PriceRetry{1, next}}, {2, PriceRetry{3, next}}}
	if !reflect.DeepEqual(marks, want) || s.PricesPending() != 2 {
		t.Fatalf("marks %+v, pending %d", marks, s.PricesPending())
	}
	// Given up: the mark goes.
	s.PutPrices([]Priced{{ID: 2}}, nil)
	// A retry mark for a killmail priced meanwhile is not written.
	s.PutPrices([]Priced{{ID: 1, Prices: map[int32]float64{1: 1}}}, nil)
	s.PutPrices([]Priced{{ID: 1, Retry: PriceRetry{Attempts: 2, Next: next}}}, nil)
	if ids := markIDs(t, s, 0); len(ids) != 0 || s.PricesPending() != 0 {
		t.Fatalf("marks %v, pending %d", ids, s.PricesPending())
	}
}
