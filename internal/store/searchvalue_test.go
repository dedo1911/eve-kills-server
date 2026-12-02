package store

import (
	"context"
	"encoding/json"
	"fmt"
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
	res, err := s.SearchByValue(context.Background(), q, valueOf, after, limit, examine, func(ref Ref, v float64, rec []byte) error {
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
	_, err := s.SearchByValue(ctx, SearchQuery{Sets: []SearchSet{{Systems: []int64{5}}}}, func([]byte) (float64, bool) { return 1, true },
		nil, 10, 1<<30, func(Ref, float64, []byte) error { return nil })
	if err != context.Canceled {
		t.Fatalf("cancelled: %v", err)
	}
}
