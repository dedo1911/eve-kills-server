package store

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

func TestOrderedValue(t *testing.T) {
	vs := []float64{math.Inf(-1), -1e18, -2.5, -1, -math.SmallestNonzeroFloat64, 0, math.SmallestNonzeroFloat64, 0.01, 1, 1.5, 4000000, 4000000.5, 1e18, math.MaxFloat64}
	for i, v := range vs {
		if got := valueOfOrdered(orderedValue(v)); got != v {
			t.Errorf("%v: back as %v", v, got)
		}
		if i > 0 && orderedValue(vs[i-1]) >= orderedValue(v) {
			t.Errorf("%v sorts before %v", v, vs[i-1])
		}
	}
	if orderedValue(math.Copysign(0, -1)) != orderedValue(0) {
		t.Error("-0 is not 0")
	}
	// The suffix sorts in the order of the search: highest value, then
	// highest ID, first.
	refs := []ValueRef{{5, 9}, {5, 3}, {4.5, 100}, {0, 7}, {-1, 8}}
	for i := 1; i < len(refs); i++ {
		a, b := suffixOf(refs[i-1]), suffixOf(refs[i])
		if bytes.Compare(a[:], b[:]) >= 0 || !refs[i].below(refs[i-1]) {
			t.Errorf("%v before %v", refs[i-1], refs[i])
		}
		if a.ref() != refs[i-1] {
			t.Errorf("%v back as %v", refs[i-1], a.ref())
		}
	}
}

// randomKillmail builds a killmail of a small world, so that conditions
// overlap: 6 systems, 8 ships, 12 characters, values with ties and some
// without a value.
func randomKillmail(t *testing.T, r *rand.Rand, id int64, day int) Killmail {
	t.Helper()
	party := func() string {
		c := 1 + r.IntN(12)
		return fmt.Sprintf(`{"character_id":%d,"corporation_id":%d,"alliance_id":%d,"ship_type_id":%d}`, c, 100+c%4, 200+c%2, 1+r.IntN(8))
	}
	var as []string
	for i := 0; i < 1+r.IntN(4); i++ {
		as = append(as, party())
	}
	esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":"2026-11-%02dT%02d:00:00Z","solar_system_id":%d,"victim":%s}`,
		strings.Join(as, ","), id, day, r.IntN(24), 1+r.IntN(6), party())
	var zkb string
	switch x := r.IntN(10); {
	case x == 0:
		zkb = `{"hash":"h"}`
	case x < 4:
		zkb = fmt.Sprintf(`{"hash":"h","totalValue":%d,"solo":%t}`, r.IntN(5)*1000, r.IntN(2) == 0)
	default:
		zkb = fmt.Sprintf(`{"hash":"h","totalValue":%.2f,"solo":%t}`, r.Float64()*1e6, r.IntN(2) == 0)
	}
	rec, err := killmail.Build([]byte(esi), []byte(zkb))
	if err != nil {
		t.Fatal(err)
	}
	return Killmail{ID: id, Day: killmail.Day(20261100 + day), Record: rec}
}

// valueKeysOf lists the value index keys stored, as text.
func valueKeysOf(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	for _, p := range []byte{prefixValue, prefixValueDay} {
		it, err := s.db.NewIter(prefixBounds([]byte{p}))
		if err != nil {
			t.Fatal(err)
		}
		for it.First(); it.Valid(); it.Next() {
			k := it.Key()
			var x valueSuffix
			copy(x[:], k[len(k)-16:])
			r := x.ref()
			if p == prefixValue {
				out = append(out, fmt.Sprintf("V%d/%d/%d/%d:%d:%g", k[1], int(k[2])<<24|int(k[3])<<16|int(k[4])<<8|int(k[5]), k[6],
					int(k[7])<<24|int(k[8])<<16|int(k[9])<<8|int(k[10]), r.ID, r.Value))
			} else {
				out = append(out, fmt.Sprintf("W%d:%d:%g", int(k[1])<<24|int(k[2])<<16|int(k[3])<<8|int(k[4]), r.ID, r.Value))
			}
		}
		if err := it.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestValueIndexRewrite(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	build := func(zkb string) []byte {
		rec, err := killmail.Build([]byte(`{"attackers":[{"character_id":2,"ship_type_id":11},{"character_id":3,"ship_type_id":11}],"killmail_id":7,"killmail_time":"2026-11-20T10:00:00Z","solar_system_id":30,"victim":{"character_id":1,"ship_type_id":10}}`), []byte(zkb))
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	keys := func(v string) string {
		if v == "" {
			return ""
		}
		return fmt.Sprintf("V4/30/0/20261120:7:%[1]s V5/10/2/20261120:7:%[1]s V5/11/1/20261120:7:%[1]s W20261120:7:%[1]s", v)
	}
	check := func(step, want string) {
		t.Helper()
		if got := strings.Join(valueKeysOf(t, s), " "); got != want {
			t.Errorf("%s: %s\nwant %s", step, got, want)
		}
	}
	// Archived, no value yet: no entries.
	if _, err := s.PutHistory([]Killmail{{ID: 7, Day: 20261120, Record: build(`{"hash":"h"}`)}}); err != nil {
		t.Fatal(err)
	}
	check("archived", "")
	// The value pass writes a value, then another (a new valuesVersion).
	for _, v := range []string{"1500.25", "1700"} {
		if _, err := s.PutComputed([]Computed{{ID: 7, Record: build(`{"hash":"h","totalValue":` + v + `,"computed":true}`)}}, nil); err != nil {
			t.Fatal(err)
		}
		check("computed "+v, keys(v))
	}
	// The live feed replaces it with zKillboard's value, then sends it
	// again with the same value, then with another.
	for i, v := range []string{"2000", "2000", "1999.99"} {
		if _, err := s.PutLive(Killmail{ID: 7, Day: 20261120, Record: build(`{"hash":"h","totalValue":` + v + `}`)}, int64(10+i), 1, int64(11+i)); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("live %d", i), keys(v))
	}
	// A live copy without a value (never from zKillboard, but the rule
	// holds): the entries go.
	if _, err := s.PutLive(Killmail{ID: 7, Day: 20261120, Record: build(`{"hash":"h"}`)}, 20, 1, 21); err != nil {
		t.Fatal(err)
	}
	check("live without value", "")
}

// resetValueIndex drops the value index as a database written before it
// existed would have none.
func resetValueIndex(t *testing.T, s *Store) {
	t.Helper()
	b := s.db.NewBatch()
	for _, p := range []byte{prefixValue, prefixValueDay} {
		if err := b.DeleteRange([]byte{p}, []byte{p + 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	b.Set(keyValueIndex, valueIndexValue(ValueIndexState{}), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	s.setValueIndexState(ValueIndexState{})
}

func TestValueIndexBackfill(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	r := rand.New(rand.NewPCG(3, 4))
	var kms []Killmail
	for i := 1; i <= 400; i++ {
		kms = append(kms, randomKillmail(t, r, int64(i), 1+r.IntN(20)))
	}
	if _, err := s.PutHistory(kms); err != nil {
		t.Fatal(err)
	}
	if !s.ValueIndexState().Done {
		t.Fatal("an empty database starts done")
	}
	want := valueKeysOf(t, s)
	if len(want) == 0 {
		t.Fatal("no entries")
	}
	resetValueIndex(t, s)
	if s.ValueIndexCovers(20261101) || len(valueKeysOf(t, s)) != 0 {
		t.Fatal("covers before the backfill")
	}

	// A few batches, then a restart, then the rest: newest day first.
	var st ValueIndexState
	var err error
	for i := 0; i < 3; i++ {
		if st, _, err = s.ValueIndexBackfill(40); err != nil {
			t.Fatal(err)
		}
	}
	if st.Done || st.Day == 0 {
		t.Fatalf("after 120: %+v", st)
	}
	for _, km := range kms {
		if km.Day > st.Day && !s.ValueIndexCovers(km.Day) {
			t.Fatalf("day %d not covered at %+v", km.Day, st)
		}
	}
	if s.ValueIndexCovers(st.Day) || s.ValueIndexCovers(0) {
		t.Fatalf("day %d covered at %+v", st.Day, st)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if got := s.ValueIndexState(); got != st {
		t.Fatalf("after a restart: %+v, want %+v", got, st)
	}
	for !st.Done {
		if st, _, err = s.ValueIndexBackfill(40); err != nil {
			t.Fatal(err)
		}
	}
	if got := valueKeysOf(t, s); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("after the backfill: %d keys, want %d", len(got), len(want))
	}
	if !s.ValueIndexCovers(0) {
		t.Fatal("done and not covering")
	}
}
