package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// valueOf reads zkb.totalValue, false when the record has none.
func valueOf(rec []byte) (float64, bool) {
	var z struct {
		TotalValue *float64 `json:"totalValue"`
	}
	if json.Unmarshal(killmail.ZKBOf(rec), &z) != nil || z.TotalValue == nil {
		return 0, false
	}
	return *z.TotalValue, true
}

func searchValues(t *testing.T, s *Store, q SearchQuery, after *ValueRef, limit, examine int) (string, ValueResult) {
	t.Helper()
	var out []string
	res, err := s.SearchByValue(context.Background(), q, after, limit, examine, func(ref Ref, v float64, rec []byte) error {
		if !strings.Contains(string(rec), fmt.Sprintf(`"killmail_id":%d,`, ref.ID)) {
			t.Fatalf("killmail %d: record %s", ref.ID, rec)
		}
		out = append(out, fmt.Sprintf("%d:%g", ref.ID, v))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " "), res
}

func TestSearchByValue(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	// System 1 on every killmail, character 1 on the odd ones. Values
	// repeat so that ties straddle the pages; every seventh killmail has
	// no value yet, like an archived one the value pass has not reached.
	var kms []Killmail
	for i := int64(1); i <= 60; i++ {
		zkb := fmt.Sprintf(`{"hash":"h","totalValue":%d,"solo":false}`, (i%9)*1000)
		if i%7 == 0 {
			zkb = `{"hash":"h"}`
		}
		char := int64(2)
		if i%2 == 1 {
			char = 1
		}
		esi := fmt.Sprintf(`{"attackers":[{"character_id":9,"ship_type_id":11}],"killmail_id":%d,"killmail_time":"2026-11-%02dT10:00:00Z","solar_system_id":1,"victim":{"character_id":%d,"ship_type_id":10}}`,
			i, 1+i/5, char)
		rec, err := killmail.Build([]byte(esi), []byte(zkb))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := killmail.Inspect(rec)
		kms = append(kms, Killmail{ID: i, Day: info.Day, Record: rec})
	}
	if _, err := s.PutHistory(kms); err != nil {
		t.Fatal(err)
	}

	// The expected order, worked out by hand from the same rule.
	want := func(keep func(i int64) bool) string {
		var out []string
		for v := int64(8); v >= 0; v-- {
			for i := int64(60); i >= 1; i-- {
				if i%7 != 0 && i%9 == v && keep(i) {
					out = append(out, fmt.Sprintf("%d:%d", i, v*1000))
				}
			}
		}
		return strings.Join(out, " ")
	}
	all := func(int64) bool { return true }

	for _, c := range []struct {
		name string
		q    SearchQuery
		want string
	}{
		{"system", SearchQuery{Sets: []SearchSet{{Systems: []int64{1}}}}, want(all)},
		{"days", SearchQuery{Sets: []SearchSet{{From: 20261101}}}, want(all)},
		{"character", SearchQuery{Sets: []SearchSet{{Characters: []int64{1}}}}, want(func(i int64) bool { return i%2 == 1 })},
		// Two sets overlapping on the odd killmails: each comes once.
		{"two sets", SearchQuery{Sets: []SearchSet{{Characters: []int64{1}}, {Systems: []int64{1}, From: 20261107}}},
			want(func(i int64) bool { return i%2 == 1 || i >= 30 })},
		// A set's record filter still applies.
		{"accept", SearchQuery{Sets: []SearchSet{{Systems: []int64{1}, Accept: func(rec []byte) bool {
			v, _ := valueOf(rec)
			return v >= 5000
		}}}}, want(func(i int64) bool { return i%9 >= 5 })},
	} {
		got, res := searchValues(t, s, c.q, nil, 1000, 1<<30)
		if got != c.want || res.More || res.Truncated {
			t.Errorf("%s: %q %+v\nwant %q", c.name, got, res, c.want)
		}
		// Paged by 4, with ties across the pages: the same answer.
		var pages []string
		var after *ValueRef
		for n := 0; ; n++ {
			got, res := searchValues(t, s, c.q, after, 4, 1<<30)
			if got != "" {
				pages = append(pages, got)
			}
			if !res.More {
				break
			}
			if n > 100 {
				t.Fatalf("%s: no end", c.name)
			}
			next := res.Next
			after = &next
		}
		if got := strings.Join(pages, " "); got != c.want {
			t.Errorf("%s paged: %q\nwant %q", c.name, got, c.want)
		}
	}

	// A page that ends exactly at the last killmail says there is no more.
	q := SearchQuery{Sets: []SearchSet{{Characters: []int64{1}}}}
	n := strings.Count(want(func(i int64) bool { return i%2 == 1 }), " ") + 1
	if _, res := searchValues(t, s, q, nil, n, 1<<30); res.More || res.Ranked != n {
		t.Fatalf("exact page: %+v, %d killmails", res, n)
	}
	if _, res := searchValues(t, s, q, nil, n-1, 1<<30); !res.More || res.Ranked != n {
		t.Fatalf("one short: %+v", res)
	}

	// The budget stops the walk: the ranking covers the newest part only,
	// and says where it stopped.
	got, res := searchValues(t, s, SearchQuery{Sets: []SearchSet{{Systems: []int64{1}}}}, nil, 1000, 40)
	if !res.Truncated || res.ScannedTo.ID == 0 {
		t.Fatalf("budget: %+v", res)
	}
	scanned := res.ScannedTo.ID
	if w := want(func(i int64) bool { return i >= scanned }); got != w {
		t.Fatalf("budget: %q\nwant %q", got, w)
	}

	// A cancelled request stops.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	big := make([]Killmail, 0, 2000)
	for i := int64(1000); i < 3000; i++ {
		big = append(big, shipFight(t, i, "2026-11-25T10:00:00Z", 5, "1/10", "2/11"))
	}
	if _, err := s.PutHistory(big); err != nil {
		t.Fatal(err)
	}
	_, err := s.SearchByValue(ctx, SearchQuery{Sets: []SearchSet{{Systems: []int64{5}}}},
		nil, 10, 1<<30, func(Ref, float64, []byte) error { return nil })
	if err != context.Canceled {
		t.Fatalf("cancelled: %v", err)
	}
}

func randomStore(t *testing.T, n int, seed uint64) *Store {
	t.Helper()
	s := open(t, t.TempDir())
	r := rand.New(rand.NewPCG(seed, 1))
	var kms []Killmail
	for i := 1; i <= n; i++ {
		kms = append(kms, randomKillmail(t, r, int64(i), 1+r.IntN(20)))
	}
	if _, err := s.PutHistory(kms); err != nil {
		t.Fatal(err)
	}
	return s
}

// completeIndexes runs the participant and search index backfills to the
// end, so that the value index looks the other dimensions up there.
func completeIndexes(t *testing.T, s *Store) {
	t.Helper()
	for _, backfill := range []func(int) (IndexState, int, error){s.IndexBackfill, s.SearchIndexBackfill} {
		for {
			st, _, err := backfill(1000)
			if err != nil {
				t.Fatal(err)
			}
			if st.Done {
				break
			}
		}
	}
	if !s.IndexComplete() || !s.SearchIndexComplete() {
		t.Fatal("indexes not complete")
	}
}

// forcePath makes every set of the searches until the cleanup small (scan)
// or not (index).
func forcePath(t *testing.T, small func(i int) bool) {
	valuePlanned = func(i int, _ bool) bool { return small(i) }
	t.Cleanup(func() { valuePlanned = nil })
}

type valuePage struct {
	got  string
	res  ValueResult
	next *ValueRef
}

func searchPage(t *testing.T, s *Store, q SearchQuery, after *ValueRef, limit int) valuePage {
	t.Helper()
	var out []string
	res, err := s.SearchByValue(context.Background(), q, after, limit, 1<<30, func(ref Ref, v float64, rec []byte) error {
		if !strings.Contains(string(rec), fmt.Sprintf(`"killmail_id":%d,`, ref.ID)) {
			t.Fatalf("killmail %d: record %s", ref.ID, rec)
		}
		out = append(out, fmt.Sprintf("%d/%d:%g", ref.ID, ref.Day, v))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	p := valuePage{got: strings.Join(out, " "), res: res}
	if res.More {
		next := res.Next
		p.next = &next
	}
	return p
}

// randomQuery draws one to three sets over the small world.
func randomQuery(r *rand.Rand) SearchQuery {
	pick := func(n, max int) []int64 {
		var ids []int64
		for i := 0; i < n; i++ {
			ids = append(ids, int64(1+r.IntN(max)))
		}
		return ids
	}
	roles := func() []Role {
		switch r.IntN(3) {
		case 0:
			return []Role{Kill}
		case 1:
			return []Role{Loss}
		}
		return nil
	}
	var q SearchQuery
	for i := 0; i < 1+r.IntN(3); i++ {
		var set SearchSet
		if r.IntN(2) == 0 {
			set.Systems = pick(1+r.IntN(2), 6)
		}
		if r.IntN(2) == 0 {
			set.Ships, set.ShipRoles = pick(1+r.IntN(2), 8), roles()
		}
		switch r.IntN(6) {
		case 0, 1:
			set.Characters, set.Sides = pick(1+r.IntN(2), 12), roles()
		case 2:
			// More keys than a candidate is looked up under.
			set.Characters, set.Sides = pick(9+r.IntN(3), 12), roles()
		}
		if r.IntN(4) == 0 {
			set.Alliances = []int64{200 + int64(r.IntN(2))}
		}
		if r.IntN(2) == 0 {
			set.From = killmail.Day(20261100 + 1 + r.IntN(15))
		}
		if r.IntN(3) == 0 {
			set.To = killmail.Day(20261100 + 10 + r.IntN(12))
		}
		if r.IntN(3) == 0 {
			lo, hi := float64(r.IntN(3))*1000, 2000+r.Float64()*8e5
			set.MinValue, set.MaxValue = &lo, &hi
			solo := r.IntN(2) == 0
			set.Accept = func(rec []byte) bool {
				v, ok := RecordValue(rec)
				return ok && v >= lo && v <= hi && strings.Contains(string(rec), fmt.Sprintf(`"solo":%t`, solo))
			}
		}
		q.Sets = append(q.Sets, set)
	}
	return q
}

// TestSearchByValueIndex checks the value index against the scan: the same
// pages, cursors and More along whole chains, with the path switching
// between the pages, for random queries.
func TestSearchByValueIndex(t *testing.T) {
	// The other dimensions read from the records, then looked up in the
	// participant and search indexes once they are complete.
	t.Run("records", func(t *testing.T) { testSearchByValueIndex(t, false) })
	t.Run("lookups", func(t *testing.T) { testSearchByValueIndex(t, true) })
}

func testSearchByValueIndex(t *testing.T, lookups bool) {
	s := randomStore(t, 400, 7)
	defer s.Close()
	if lookups {
		completeIndexes(t, s)
	}
	r := rand.New(rand.NewPCG(11, 2))
	paths := map[string]int{}
	for qi := 0; qi < 30; qi++ {
		q := randomQuery(r)
		limit := 3 + r.IntN(8)
		if qi%10 == 0 {
			limit = 1000
		}
		forcePath(t, func(int) bool { return true })
		var want []string
		var after *ValueRef
		for n := 0; ; n++ {
			p := searchPage(t, s, q, after, limit)
			if p.res.Path != PathScan || p.res.Truncated {
				t.Fatalf("query %d: scan answered %+v", qi, p.res)
			}
			if p.got != "" {
				want = append(want, p.got)
			}
			if p.next == nil {
				break
			}
			after = p.next
		}
		// The index, every set or some, switching with the scan each page.
		for variant := 0; variant < 3; variant++ {
			var got []string
			after = nil
			for n := 0; ; n++ {
				v, page := variant, n
				forcePath(t, func(i int) bool {
					switch v {
					case 0:
						return false
					case 1:
						return i%2 == 1
					}
					return (page+i)%2 == 1
				})
				p := searchPage(t, s, q, after, limit)
				paths[p.res.Path]++
				if p.res.Truncated {
					t.Fatalf("query %d: truncated %+v", qi, p.res)
				}
				if p.got != "" {
					got = append(got, p.got)
				}
				if p.next == nil {
					break
				}
				if n > 2000 {
					t.Fatalf("query %d: no end", qi)
				}
				after = p.next
			}
			if g, w := strings.Join(got, " "), strings.Join(want, " "); g != w {
				t.Fatalf("query %d variant %d (limit %d, %+v):\n got %s\nwant %s", qi, variant, limit, q, g, w)
			}
		}
	}
	if paths[PathIndex] == 0 {
		t.Fatalf("paths: %v", paths)
	}
}

// TestSearchByValueBackfill checks the scan stands in while the value
// index backfill has not reached a window.
func TestSearchByValueBackfill(t *testing.T) {
	s := randomStore(t, 400, 3)
	defer s.Close()
	resetValueIndex(t, s)
	forcePath(t, func(int) bool { return false })
	q := func(from killmail.Day) SearchQuery { return SearchQuery{Sets: []SearchSet{{From: from}}} }
	scanned := searchPage(t, s, q(20261115), nil, 1000)
	if scanned.res.Path != PathBackfill || scanned.got == "" {
		t.Fatalf("before the backfill: %+v", scanned.res)
	}
	var st ValueIndexState
	var err error
	for i := 0; i < 3; i++ {
		if st, _, err = s.ValueIndexBackfill(40); err != nil {
			t.Fatal(err)
		}
	}
	from := st.Day + 1
	p := searchPage(t, s, q(from), nil, 1000)
	if p.res.Path != PathIndex {
		t.Fatalf("window after the backfill's day: %+v", p.res)
	}
	forcePath(t, func(int) bool { return true })
	if w := searchPage(t, s, q(from), nil, 1000); w.got != p.got {
		t.Fatalf("window after the backfill's day:\n got %s\nwant %s", p.got, w.got)
	}
	forcePath(t, func(int) bool { return false })
	if p := searchPage(t, s, q(st.Day), nil, 1000); p.res.Path != PathBackfill {
		t.Fatalf("window from the backfill's day: %+v", p.res)
	}
	for !st.Done {
		if st, _, err = s.ValueIndexBackfill(40); err != nil {
			t.Fatal(err)
		}
	}
	if p := searchPage(t, s, q(20261115), nil, 1000); p.res.Path != PathIndex || p.got != scanned.got {
		t.Fatalf("after the backfill: %+v\n got %s\nwant %s", p.res, p.got, scanned.got)
	}
}

func TestSearchByValueBudget(t *testing.T) {
	s := randomStore(t, 600, 5)
	defer s.Close()
	forcePath(t, func(int) bool { return false })
	q := SearchQuery{Sets: []SearchSet{{Systems: []int64{1, 2}, Characters: []int64{3}}}}
	want := searchPage(t, s, q, nil, 5)
	if want.res.Path != PathIndex {
		t.Fatalf("index: %+v", want.res)
	}
	old := valueIndexExamine
	valueIndexExamine = 10
	defer func() { valueIndexExamine = old }()
	got := searchPage(t, s, q, nil, 5)
	if got.res.Path != PathBudget || got.got != want.got || got.res.More != want.res.More || got.res.Next != want.res.Next {
		t.Fatalf("budget: %+v %s\nwant %+v %s", got.res, got.got, want.res, want.got)
	}
}

// TestValuePlans checks the choice between the scan and the index.
func TestValuePlans(t *testing.T) {
	s := randomStore(t, 3000, 9)
	defer s.Close()
	plan := func(set SearchSet, limit int) valuePlan {
		t.Helper()
		n := 0
		ps, err := s.valuePlans(SearchQuery{Sets: []SearchSet{set}}, limit, &n)
		if err != nil {
			t.Fatal(err)
		}
		return ps[0]
	}
	// Every killmail of the days: the index, from W.
	if p := plan(SearchSet{From: 20261101}, 10); p.small || p.drive != 0 {
		t.Errorf("days: %+v", p)
	}
	// A system: the index, driven by it.
	if p := plan(SearchSet{Systems: []int64{1}}, 10); p.small || p.drive != System {
		t.Errorf("system: %+v", p)
	}
	// A system and a ship: driven by the smaller.
	if p := plan(SearchSet{Systems: []int64{1, 2, 3, 4, 5}, Ships: []int64{1}, ShipRoles: []Role{Loss}}, 10); p.small || p.drive != ShipType {
		t.Errorf("system and ship: %+v", p)
	}
	// A rare character among many killmails: scanned. One with a bigger
	// page in proportion: driven by the killmails of the days.
	rare := SearchSet{Characters: []int64{1}, Sides: []Role{Loss}, From: 20261120}
	if p := plan(rare, 1); !p.small {
		t.Errorf("rare character: %+v", p)
	}
	if p := plan(SearchSet{Characters: []int64{1, 2, 3, 4, 5, 6}}, 10); p.small || p.drive != 0 {
		t.Errorf("common characters: %+v", p)
	}
}
