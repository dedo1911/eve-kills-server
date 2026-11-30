package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// shipFight builds a killmail in a system: victim and attackers as
// "char/ship", with 0 for none.
func shipFight(t *testing.T, id int64, at string, system int64, victim string, attackers ...string) Killmail {
	t.Helper()
	party := func(s string) string {
		var c, ship int64
		fmt.Sscanf(s, "%d/%d", &c, &ship)
		return fmt.Sprintf(`{"character_id":%d,"ship_type_id":%d}`, c, ship)
	}
	var as []string
	for _, a := range attackers {
		as = append(as, party(a))
	}
	esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":%q,"solar_system_id":%d,"victim":%s}`,
		strings.Join(as, ","), id, at, system, party(victim))
	rec, err := killmail.Build([]byte(esi), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	info, err := killmail.Inspect(rec)
	if err != nil {
		t.Fatal(err)
	}
	return Killmail{ID: id, Day: info.Day, Record: rec}
}

func searchIDs(t *testing.T, s *Store, q SearchQuery, limit, examine int) (string, SearchResult) {
	t.Helper()
	var ids []string
	res, err := s.Search(q, limit, examine, func(ref Ref, rec []byte) error {
		if !strings.Contains(string(rec), fmt.Sprintf(`"killmail_id":%d,`, ref.ID)) {
			t.Fatalf("killmail %d: record %s", ref.ID, rec)
		}
		ids = append(ids, fmt.Sprint(ref.ID))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(ids, " "), res
}

// searchKeys counts the search index keys of a killmail.
func searchKeys(t *testing.T, s *Store, id int64) int {
	t.Helper()
	it, err := s.db.NewIter(prefixBounds([]byte{prefixSearch}))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	n := 0
	for it.First(); it.Valid(); it.Next() {
		if refOf(it.Key()).ID == id {
			n++
		}
	}
	return n
}

func searchFixture(t *testing.T, s *Store) {
	t.Helper()
	// Systems 1 and 2; ships 10, 11, 12.
	_, err := s.PutHistory([]Killmail{
		shipFight(t, 500, "2026-11-20T10:00:00Z", 1, "2/10", "1/11", "3/11", "4/11"),
		shipFight(t, 510, "2026-11-21T10:00:00Z", 2, "1/11", "2/10"),
		shipFight(t, 490, "2026-11-22T10:00:00Z", 1, "2/12", "1/10"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutLive(shipFight(t, 520, "2026-11-23T10:00:00Z", 2, "3/10", "5/10"), 1, 1, 2); err != nil {
		t.Fatal(err)
	}
}

func TestSearchIndex(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	searchFixture(t, s)

	// The system, the victim's ship and one key for three attackers in the
	// same ship.
	if n := searchKeys(t, s, 500); n != 3 {
		t.Fatalf("killmail 500: %d keys", n)
	}
	// The victim and the attacker in the same ship: one key each role.
	if n := searchKeys(t, s, 520); n != 3 {
		t.Fatalf("killmail 520: %d keys", n)
	}
	for _, c := range []struct {
		set  SearchSet
		want string
	}{
		{SearchSet{Systems: []int64{1}}, "490 500"},
		{SearchSet{Systems: []int64{1, 2}}, "520 490 510 500"},
		{SearchSet{Ships: []int64{10}}, "520 490 510 500"},
		{SearchSet{Ships: []int64{10}, ShipRoles: []Role{Loss}}, "520 500"},
		{SearchSet{Ships: []int64{10}, ShipRoles: []Role{Kill}}, "520 490 510"},
		{SearchSet{Ships: []int64{11}, Systems: []int64{1}}, "500"},
		{SearchSet{Systems: []int64{1}, Characters: []int64{1}, Sides: []Role{Kill}}, "490 500"},
		{SearchSet{Systems: []int64{2}, Characters: []int64{1}}, "510"},
		{SearchSet{Systems: []int64{1}, From: 20261121}, "490"},
		{SearchSet{From: 20261121, To: 20261122}, "490 510"},
		{SearchSet{Systems: []int64{3}}, ""},
	} {
		if got, res := searchIDs(t, s, SearchQuery{Sets: []SearchSet{c.set}}, 10, 1000); got != c.want || res.More {
			t.Errorf("%+v: %q more %v, want %q", c.set, got, res.More, c.want)
		}
	}
	// Two sets: 490 and 500 match both and come once.
	q := SearchQuery{Sets: []SearchSet{{Systems: []int64{1}}, {Characters: []int64{1}}}}
	if got, _ := searchIDs(t, s, q, 10, 1000); got != "490 510 500" {
		t.Fatalf("two sets: %s", got)
	}
	// A record filter of one set does not hide a killmail another set takes.
	q = SearchQuery{Sets: []SearchSet{
		{Systems: []int64{1}, Accept: func([]byte) bool { return false }},
		{Ships: []int64{12}},
	}}
	if got, _ := searchIDs(t, s, q, 10, 1000); got != "490" {
		t.Fatalf("accept: %s", got)
	}
	// The limit.
	got, res := searchIDs(t, s, SearchQuery{Sets: []SearchSet{{Ships: []int64{10}}}}, 2, 1000)
	if got != "520 490" || !res.More || res.Next.ID != 490 {
		t.Fatalf("limit: %s %+v", got, res)
	}
	got, res = searchIDs(t, s, SearchQuery{Sets: []SearchSet{{Ships: []int64{10}}}, Before: &res.Next}, 2, 1000)
	if got != "510 500" || !res.More {
		t.Fatalf("page 2: %s %+v", got, res)
	}
	if got, res = searchIDs(t, s, SearchQuery{Sets: []SearchSet{{Ships: []int64{10}}}, Before: &res.Next}, 2, 1000); got != "" || res.More {
		t.Fatalf("page 3: %s %+v", got, res)
	}
}

// TestSearchExamine pages with a budget too small for one killmail a page:
// every page moves on, and the pages together give the whole answer.
func TestSearchExamine(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	var kms []Killmail
	// Character 1 is on every tenth killmail, system 7 on every third:
	// both on every thirtieth.
	for i := int64(1); i <= 300; i++ {
		system, char := int64(8), int64(2)
		if i%3 == 0 {
			system = 7
		}
		if i%10 == 0 {
			char = 1
		}
		kms = append(kms, shipFight(t, i, fmt.Sprintf("2026-11-%02dT10:00:00Z", 1+i/20), system, fmt.Sprintf("%d/10", char), "9/11"))
	}
	if _, err := s.PutHistory(kms); err != nil {
		t.Fatal(err)
	}
	for _, q := range []SearchQuery{
		{Sets: []SearchSet{{Systems: []int64{7}, Characters: []int64{1}}}},
		{Sets: []SearchSet{{Systems: []int64{7}, Characters: []int64{1}}, {Systems: []int64{8}, Characters: []int64{1}, From: 20261114}}},
		{Sets: []SearchSet{{From: 20261101, Accept: func(rec []byte) bool { return strings.Contains(string(rec), `"character_id":1,`) }}}},
	} {
		want, _ := searchIDs(t, s, q, 1000, 1<<30)
		var all []string
		pages := 0
		for {
			got, res := searchIDs(t, s, q, 1000, 5)
			if got != "" {
				all = append(all, got)
			}
			pages++
			if !res.More {
				break
			}
			if q.Before != nil && !res.Next.less(*q.Before) {
				t.Fatalf("page %d did not move: %+v after %+v", pages, res.Next, *q.Before)
			}
			next := res.Next
			q.Before = &next
		}
		if got := strings.Join(all, " "); got != want || pages < 3 {
			t.Fatalf("paged %q in %d pages, want %q", got, pages, want)
		}
	}
}

func TestSearchIndexBackfill(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	// Killmails stored by a version without the search index: records and
	// the participant index, as that version wrote them.
	b := s.db.NewBatch()
	for _, k := range []Killmail{
		shipFight(t, 500, "2026-11-20T10:00:00Z", 1, "2/10", "1/11"),
		shipFight(t, 510, "2026-11-21T10:00:00Z", 1, "1/11", "2/10"),
		shipFight(t, 520, "2026-11-22T10:00:00Z", 2, "2/10", "1/11"),
	} {
		b.Set(killmailKey(k.ID), encodeRecord(SourceHistory, k.Record), nil)
		b.Set(dayKey(k.Day, k.ID), nil, nil)
		p, _ := killmail.ReadParties(k.Record)
		addIndex(b, k.ID, k.Day, p)
	}
	b.Set(killmailKey(530), encodeRecord(SourceHistory, []byte(`{"killmail_id":530,"victim":"broken"}`)), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	b.Close()
	if _, _, err := s.IndexBackfill(100); err != nil || !s.IndexComplete() {
		t.Fatalf("participant index: %v", err)
	}
	if s.SearchIndexComplete() {
		t.Fatal("complete before the backfill")
	}
	sys1 := SearchQuery{Sets: []SearchSet{{Systems: []int64{1}}}}
	if got, _ := searchIDs(t, s, sys1, 10, 1000); got != "" {
		t.Fatalf("indexed before the backfill: %s", got)
	}

	st, n, err := s.SearchIndexBackfill(2)
	if err != nil || n != 2 || st.Done || st.After != 510 {
		t.Fatalf("first batch: %+v %d %v", st, n, err)
	}
	// It resumes after a restart.
	s.Close()
	s = open(t, dir)
	if st, _ := s.SearchIndexState(); st.After != 510 || st.Done || s.SearchIndexComplete() {
		t.Fatalf("after reopen: %+v", st)
	}
	if !s.IndexComplete() {
		t.Fatal("the participant index lost its state")
	}
	// A killmail stored meanwhile is indexed by its own write.
	s.PutHistory([]Killmail{shipFight(t, 505, "2026-11-20T12:00:00Z", 1, "9/12", "1/11")})
	st, n, err = s.SearchIndexBackfill(10)
	if err != nil || n != 2 || !st.Done || st.After != 530 || !s.SearchIndexComplete() {
		t.Fatalf("last batch: %+v %d %v", st, n, err)
	}
	if got, _ := searchIDs(t, s, sys1, 10, 1000); got != "510 505 500" {
		t.Fatalf("after the backfill: %s", got)
	}
	if st, n, err := s.SearchIndexBackfill(10); err != nil || n != 0 || !st.Done {
		t.Fatalf("after done: %+v %d %v", st, n, err)
	}

	// A new layout of the participant index leaves the search index alone.
	if err := s.db.Set(keyIndex, []byte{indexVersion + 1, 1, 0, 0, 0, 0, 0, 0, 0, 0}, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if s.IndexComplete() || !s.SearchIndexComplete() {
		t.Fatalf("after an index layout change: index %v search %v", s.IndexComplete(), s.SearchIndexComplete())
	}
	if got, _ := searchIDs(t, s, sys1, 10, 1000); got != "510 505 500" {
		t.Fatalf("search entries after an index layout change: %s", got)
	}
}
