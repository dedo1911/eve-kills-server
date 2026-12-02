package store

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// synth describes a synthetic database: days of killmails ending on the
// day before end, perDay each, with Zipf-distributed entities.
type synth struct {
	days, perDay int
	end          time.Time
	seed         uint64
}

// synthEntities are the populations the generator draws from, each with a
// Zipf law: a few big alliances, systems and ships, a long tail.
type synthEntities struct {
	r                                   *rand.Rand
	chars, corps, alliances, sys, ships *rand.Zipf
	items                               *rand.Zipf
}

func newSynthEntities(seed uint64) *synthEntities {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	return &synthEntities{
		r:         r,
		chars:     rand.NewZipf(r, 1.1, 2, 400000),
		corps:     rand.NewZipf(r, 1.1, 2, 40000),
		alliances: rand.NewZipf(r, 1.2, 2, 3000),
		sys:       rand.NewZipf(r, 1.1, 2, 8000),
		ships:     rand.NewZipf(r, 1.3, 2, 400),
		items:     rand.NewZipf(r, 1.2, 2, 5000),
	}
}

// party draws a character with its corporation and alliance, derived from
// the character so that they stay together.
func (e *synthEntities) party() (char, corp, alliance, ship int64) {
	c := e.chars.Uint64()
	char = 90000000 + int64(c)
	corp = 98000000 + int64((c*7919)%40000)
	if c%5 != 0 {
		alliance = 99000000 + int64((c*104729)%3000)
	}
	return char, corp, alliance, 580 + int64(e.ships.Uint64())
}

// record builds one killmail: 1 to 300 attackers (mostly few), 4 to 19
// item lines, and a log-normal value.
func (e *synthEntities) record(id int64, t time.Time) ([]byte, error) {
	var b strings.Builder
	n := 1 + int(math.Min(299, math.Floor(math.Exp(e.r.Float64()*e.r.Float64()*5.7))))
	b.WriteString(`{"attackers":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		c, co, a, sh := e.party()
		fmt.Fprintf(&b, `{"alliance_id":%d,"character_id":%d,"corporation_id":%d,"damage_done":%d,"final_blow":%t,"security_status":-1.2,"ship_type_id":%d,"weapon_type_id":%d}`,
			a, c, co, 100+e.r.IntN(5000), i == 0, sh, 2000+e.r.IntN(300))
	}
	c, co, a, sh := e.party()
	fmt.Fprintf(&b, `],"killmail_id":%d,"killmail_time":"%s","solar_system_id":%d,"victim":{"alliance_id":%d,"character_id":%d,"corporation_id":%d,"damage_taken":%d,"items":[`,
		id, t.Format(time.RFC3339), 30000000+int64(e.sys.Uint64()), a, c, co, 1000+e.r.IntN(50000))
	items := 4 + e.r.IntN(16)
	for i := 0; i < items; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"flag":%d,"item_type_id":%d,"quantity_destroyed":%d,"singleton":0}`, 11+e.r.IntN(30), 1000+e.items.Uint64(), 1+e.r.IntN(50))
	}
	fmt.Fprintf(&b, `],"position":{"x":1.5e12,"y":-2.1e11,"z":3.3e12},"ship_type_id":%d}}`, sh)
	value := math.Round(math.Exp(15+e.r.NormFloat64()*2.2)*100) / 100
	zkb := fmt.Sprintf(`{"locationID":40000000,"hash":"%016x","fittedValue":%.2f,"droppedValue":0,"destroyedValue":%.2f,"totalValue":%.2f,"points":%d,"npc":false,"solo":%t,"awox":false}`,
		e.r.Uint64(), value/2, value, value, 1+e.r.IntN(100), n == 1)
	return killmail.Build([]byte(b.String()), []byte(zkb))
}

// build fills a store with the synthetic killmails, a day at a time.
func (sy synth) build(tb testing.TB, s *Store) {
	tb.Helper()
	e := newSynthEntities(sy.seed)
	id := int64(130000000)
	start := sy.end.AddDate(0, 0, -sy.days)
	for d := 0; d < sy.days; d++ {
		day := start.AddDate(0, 0, d)
		kms := make([]Killmail, 0, sy.perDay)
		for i := 0; i < sy.perDay; i++ {
			id++
			t := day.Add(time.Duration(int64(i) * int64(24*time.Hour) / int64(sy.perDay)))
			rec, err := e.record(id, t)
			if err != nil {
				tb.Fatal(err)
			}
			kms = append(kms, Killmail{ID: id, Day: killmail.DayOf(t), Record: rec})
			if len(kms) == 2000 {
				if _, err := s.PutHistory(kms); err != nil {
					tb.Fatal(err)
				}
				kms = kms[:0]
			}
		}
		if _, err := s.PutHistory(kms); err != nil {
			tb.Fatal(err)
		}
	}
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// TestValueIndexSize measures the value index on a synthetic database:
// VALUE_SIZE=1 go test -run TestValueIndexSize ./internal/store/
// (VALUE_DAYS, VALUE_PER_DAY to size it).
func TestValueIndexSize(t *testing.T) {
	if os.Getenv("VALUE_SIZE") == "" {
		t.Skip("VALUE_SIZE=1 to measure")
	}
	s, err := Open(t.TempDir(), Options{CacheBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sy := synth{days: envInt("VALUE_DAYS", 7), perDay: envInt("VALUE_PER_DAY", 16165), end: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), seed: 1}
	sy.build(t, s)
	if err := s.db.Compact(t.Context(), []byte{0}, []byte{0xff}, true); err != nil {
		t.Fatal(err)
	}
	n := float64(sy.days * sy.perDay)
	size := func(lo, hi byte) float64 {
		u, err := s.db.EstimateDiskUsage([]byte{lo}, []byte{hi})
		if err != nil {
			t.Fatal(err)
		}
		return float64(u)
	}
	count := func(p byte) int {
		it, _ := s.db.NewIter(&pebble.IterOptions{LowerBound: []byte{p}, UpperBound: []byte{p + 1}})
		defer it.Close()
		c := 0
		for it.First(); it.Valid(); it.Next() {
			c++
		}
		return c
	}
	for _, p := range []byte{'k', 'i', 'g', 'V', 'W'} {
		c := count(p)
		t.Logf("%c: %d keys (%.2f a killmail), %.1f bytes a killmail, %.1f a key", p, c, float64(c)/n, size(p, p+1)/n, size(p, p+1)/float64(c))
	}
}

// TestValueBench times a page of the search by value through the value
// index and through the scan on a synthetic database:
// VALUE_BENCH=1 go test -run TestValueBench -v ./internal/store/
// VALUE_DAYS and VALUE_PER_DAY size it (30 days of 16,165 by default),
// VALUE_BENCH_DIR keeps it between runs.
func TestValueBench(t *testing.T) {
	if os.Getenv("VALUE_BENCH") == "" {
		t.Skip("VALUE_BENCH=1 to measure")
	}
	sy := synth{days: envInt("VALUE_DAYS", 30), perDay: envInt("VALUE_PER_DAY", 16165), end: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), seed: 1}
	dir := os.Getenv("VALUE_BENCH_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	s, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Total() == 0 {
		start := time.Now()
		sy.build(t, s)
		if err := s.db.Compact(t.Context(), []byte{0}, []byte{0xff}, true); err != nil {
			t.Fatal(err)
		}
		t.Logf("built %d killmails in %s", s.Total(), time.Since(start).Round(time.Second))
	}
	if !s.IndexComplete() || !s.SearchIndexComplete() {
		for _, backfill := range []func(int) (IndexState, int, error){s.IndexBackfill, s.SearchIndexBackfill} {
			for st := (IndexState{}); !st.Done; {
				if st, _, err = backfill(10000); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	end := killmail.DayOf(sy.end)
	day := func(back int) killmail.Day { return killmail.DayOf(sy.end.AddDate(0, 0, -back)) }
	region := make([]int64, 90)
	for i := range region {
		region[i] = 30000000 + int64(i)*7
	}
	min := 1e9
	cases := []struct {
		name string
		set  SearchSet
	}{
		{"every killmail, 7 days", SearchSet{From: day(7)}},
		{"every killmail, whole window", SearchSet{From: day(sy.days)}},
		{"every killmail, whole window, min 1B", SearchSet{From: day(sy.days), MinValue: &min, Accept: func(rec []byte) bool { v, _ := RecordValue(rec); return v >= min }}},
		{"biggest system", SearchSet{Systems: []int64{30000000}, From: day(sy.days)}},
		{"region of 90 systems", SearchSet{Systems: region, From: day(sy.days)}},
		{"region of 90 systems, 7 days", SearchSet{Systems: region, From: day(7)}},
		{"biggest ship, victim", SearchSet{Ships: []int64{580}, ShipRoles: []Role{Loss}, From: day(sy.days)}},
		{"big alliance", SearchSet{Alliances: []int64{99002729}, From: day(sy.days)}},
		{"big alliance, kills", SearchSet{Alliances: []int64{99002729}, Sides: []Role{Kill}, From: day(sy.days)}},
		{"mid alliance", SearchSet{Alliances: []int64{99000000 + (61*104729)%3000}, From: day(sy.days)}},
		{"character", SearchSet{Characters: []int64{90000050}, From: day(sy.days)}},
		{"rare character", SearchSet{Characters: []int64{90005000}, From: day(sy.days)}},
		{"system and alliance", SearchSet{Systems: []int64{30000000}, Alliances: []int64{99002729}, From: day(sy.days)}},
		{"limit 1000: every killmail, whole window", SearchSet{From: day(sy.days)}},
		{"limit 1000: big alliance", SearchSet{Alliances: []int64{99002729}, From: day(sy.days)}},
		{"limit 1000: character", SearchSet{Characters: []int64{90000050}, From: day(sy.days)}},
	}
	_ = end
	limit := 100
	run := func(set SearchSet, after *ValueRef, small *bool) (time.Duration, ValueResult, string) {
		if small != nil {
			valuePlanned = func(int, bool) bool { return *small }
			defer func() { valuePlanned = nil }()
		}
		var best time.Duration
		var res ValueResult
		var got []string
		for i := 0; i < 3; i++ {
			got = got[:0]
			start := time.Now()
			res, err = s.SearchByValue(t.Context(), SearchQuery{Sets: []SearchSet{set}}, after, limit, 1000000, func(ref Ref, v float64, rec []byte) error {
				got = append(got, strconv.FormatInt(ref.ID, 10))
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); i == 0 || d < best {
				best = d
			}
		}
		return best, res, strings.Join(got, " ")
	}
	yes, no := true, false
	t.Logf("%-40s %10s %8s %9s | %10s %9s %s", "page of 100", "planned", "path", "examined", "scan", "examined", "truncated")
	for _, c := range cases {
		if strings.HasPrefix(c.name, "limit 1000") {
			limit = 1000
		}
		dp, rp, gp := run(c.set, nil, nil)
		ds, rs, gs := run(c.set, nil, &yes)
		di, ri, gi := run(c.set, nil, &no)
		same := gi == gp
		if !rs.Truncated && gs != gi {
			t.Errorf("%s: the index and the scan differ", c.name)
		}
		t.Logf("%-40s %10s %8s %9d | %10s %9d %v (index forced %s %s, same %v)", c.name, dp.Round(time.Microsecond), rp.Path, rp.Examined,
			ds.Round(time.Microsecond), rs.Examined, rs.Truncated, di.Round(time.Microsecond), ri.Path, same)
		if rp.More {
			next := rp.Next
			d2, r2, _ := run(c.set, &next, nil)
			t.Logf("%-40s %10s %8s %9d", "  next page", d2.Round(time.Microsecond), r2.Path, r2.Examined)
		}
	}
	// The backfill of the whole database, from scratch.
	b := s.db.NewBatch()
	for _, p := range []byte{prefixValue, prefixValueDay} {
		b.DeleteRange([]byte{p}, []byte{p + 1}, nil)
	}
	b.Set(keyValueIndex, valueIndexValue(ValueIndexState{}), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	s.setValueIndexState(ValueIndexState{})
	start, walked := time.Now(), 0
	for st := (ValueIndexState{}); !st.Done; {
		var n int
		if st, n, err = s.ValueIndexBackfill(1000); err != nil {
			t.Fatal(err)
		}
		walked += n
	}
	took := time.Since(start)
	t.Logf("value index backfill: %d killmails in %s, %.0f a second", walked, took.Round(time.Millisecond), float64(walked)/took.Seconds())
}
