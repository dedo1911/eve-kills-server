package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// fight builds a killmail: victim and attackers as "char/corp/alliance",
// with 0 for none.
func fight(t *testing.T, id int64, at, victim string, attackers ...string) Killmail {
	t.Helper()
	party := func(s string) string {
		var c, co, al int64
		fmt.Sscanf(s, "%d/%d/%d", &c, &co, &al)
		var f []string
		for _, kv := range []struct {
			k string
			v int64
		}{{"alliance_id", al}, {"character_id", c}, {"corporation_id", co}} {
			if kv.v != 0 {
				f = append(f, fmt.Sprintf("%q:%d", kv.k, kv.v))
			}
		}
		return "{" + strings.Join(f, ",") + "}"
	}
	var as []string
	for _, a := range attackers {
		as = append(as, party(a))
	}
	esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":%q,"victim":%s}`, strings.Join(as, ","), id, at, party(victim))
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

func scanIDs(t *testing.T, s *Store, q IndexQuery, limit int) string {
	t.Helper()
	var ids []string
	err := s.ScanIndex(q, limit, func(ref Ref, rec []byte) error {
		if !strings.Contains(string(rec), fmt.Sprintf(`"killmail_id":%d,`, ref.ID)) {
			t.Fatalf("killmail %d: record %s", ref.ID, rec)
		}
		ids = append(ids, fmt.Sprint(ref.ID))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(ids, " ")
}

func indexFixture(t *testing.T, s *Store) {
	t.Helper()
	// Character 1 (corp 10, alliance 100) kills 2 twice and loses to 2 once;
	// 3 and 1 share corp 10, and 5 kills a corpmate (an awox).
	_, err := s.PutHistory([]Killmail{
		fight(t, 500, "2026-11-20T10:00:00Z", "2/20/200", "1/10/100", "3/10/100", "0/1000125/0"),
		fight(t, 510, "2026-11-21T10:00:00Z", "1/10/100", "2/20/200"),
		fight(t, 490, "2026-11-22T10:00:00Z", "2/20/0", "1/10/100", "1/10/100"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutLive(fight(t, 520, "2026-11-23T10:00:00Z", "3/10/100", "5/10/100"), 1, 1, 2); err != nil {
		t.Fatal(err)
	}
}

func TestIndex(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	indexFixture(t, s)

	// Newest first by day: 490 is on the 22nd, after 510.
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}}, 10); got != "490 510 500" {
		t.Fatalf("character 1: %s", got)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}, Roles: []Role{Loss}}, 10); got != "510" {
		t.Fatalf("losses: %s", got)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}, Roles: []Role{Kill}}, 10); got != "490 500" {
		t.Fatalf("kills: %s", got)
	}
	// Corp 10 is on both sides of 520: listed once.
	if got := scanIDs(t, s, IndexQuery{Kind: Corporation, IDs: []int64{10}}, 10); got != "520 490 510 500" {
		t.Fatalf("corporation: %s", got)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Alliance, IDs: []int64{200}}, 10); got != "510 500" {
		t.Fatalf("alliance: %s", got)
	}
	// Pages, and periods.
	if got := scanIDs(t, s, IndexQuery{Kind: Corporation, IDs: []int64{10}}, 2); got != "520 490" {
		t.Fatalf("page 1: %s", got)
	}
	before, ok, err := s.RefOf(490)
	if err != nil || !ok || before.Day != 20261122 {
		t.Fatalf("RefOf: %+v %v %v", before, ok, err)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Corporation, IDs: []int64{10}, Before: &before}, 2); got != "510 500" {
		t.Fatalf("page 2: %s", got)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Corporation, IDs: []int64{10}, From: 20261121, To: 20261122}, 10); got != "490 510" {
		t.Fatalf("period: %s", got)
	}
	// Several characters at once: 500 has both 1 and 3, listed once.
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{3, 1}}, 10); got != "520 490 510 500" {
		t.Fatalf("characters 1 and 3: %s", got)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1000125}}, 10); got != "" {
		t.Fatalf("an NPC corporation is no character: %s", got)
	}

	per, total, err := s.CountIndex(IndexQuery{Kind: Character, IDs: []int64{1, 3, 4}})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(per) != "map[1:{2 1} 3:{1 1} 4:{0 0}]" || total != (Tally{Kills: 2, Losses: 2}) {
		t.Fatalf("counts: %v %v", per, total)
	}
	per, total, _ = s.CountIndex(IndexQuery{Kind: Corporation, IDs: []int64{10}, From: 20261123})
	if fmt.Sprint(per) != "map[10:{1 1}]" || total != (Tally{Kills: 1, Losses: 1}) {
		t.Fatalf("awox counts: %v %v", per, total)
	}
	if per, _, _ := s.CountIndex(IndexQuery{Kind: Corporation, IDs: []int64{1000125}}); per[1000125] != (Tally{Kills: 1}) {
		t.Fatalf("NPC corporation: %v", per)
	}

	// A copy from the live feed replaces the archive's and keeps its entries.
	if _, err := s.PutLive(fight(t, 500, "2026-11-20T10:00:00Z", "2/20/200", "1/10/100", "3/10/100", "0/1000125/0"), 2, 2, 3); err != nil {
		t.Fatal(err)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}}, 10); got != "490 510 500" {
		t.Fatalf("after the live copy: %s", got)
	}
}

func TestIndexBackfill(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	// Killmails stored by a version without the index: records only.
	b := s.db.NewBatch()
	for _, k := range []Killmail{
		fight(t, 500, "2026-11-20T10:00:00Z", "2/20/200", "1/10/100"),
		fight(t, 510, "2026-11-21T10:00:00Z", "1/10/100", "2/20/200"),
		fight(t, 520, "2026-11-22T10:00:00Z", "2/20/200", "1/10/100"),
	} {
		b.Set(killmailKey(k.ID), encodeRecord(SourceHistory, k.Record), nil)
		b.Set(dayKey(k.Day, k.ID), nil, nil)
	}
	b.Set(killmailKey(530), encodeRecord(SourceHistory, []byte(`{"killmail_id":530,"victim":"broken"}`)), nil)
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	b.Close()
	if s.IndexComplete() {
		t.Fatal("complete before the backfill")
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}}, 10); got != "" {
		t.Fatalf("indexed before the backfill: %s", got)
	}

	st, n, err := s.IndexBackfill(2)
	if err != nil || n != 2 || st.Done || st.After != 510 {
		t.Fatalf("first batch: %+v %d %v", st, n, err)
	}
	// It resumes after a restart.
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if st, _ := s.IndexState(); st.After != 510 || st.Done || s.IndexComplete() {
		t.Fatalf("after reopen: %+v", st)
	}
	// A killmail stored meanwhile is indexed by its own write.
	s.PutHistory([]Killmail{fight(t, 505, "2026-11-20T12:00:00Z", "1/10/100", "9/90/0")})
	st, n, err = s.IndexBackfill(10)
	if err != nil || n != 2 || !st.Done || st.After != 530 || !s.IndexComplete() {
		t.Fatalf("last batch: %+v %d %v", st, n, err)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}}, 10); got != "520 510 505 500" {
		t.Fatalf("after the backfill: %s", got)
	}
	if st, n, err := s.IndexBackfill(10); err != nil || n != 0 || !st.Done {
		t.Fatalf("after done: %+v %d %v", st, n, err)
	}
	if id, err := s.LastID(); err != nil || id != 530 {
		t.Fatalf("LastID: %d %v", id, err)
	}
}

func TestIndexVersion(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	indexFixture(t, s)
	s.IndexBackfill(100)
	if !s.IndexComplete() {
		t.Fatal("not complete")
	}
	// An index of another layout is dropped and built again.
	if err := s.db.Set(keyIndex, []byte{indexVersion + 1, 1, 0, 0, 0, 0, 0, 0, 0, 0}, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if s.IndexComplete() {
		t.Fatal("complete after a layout change")
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}}, 10); got != "" {
		t.Fatalf("old entries kept: %s", got)
	}
	if _, _, err := s.IndexBackfill(100); err != nil || !s.IndexComplete() {
		t.Fatal(err)
	}
	if got := scanIDs(t, s, IndexQuery{Kind: Character, IDs: []int64{1}}, 10); got != "490 510 500" {
		t.Fatalf("rebuilt: %s", got)
	}
}

func TestComputedValues(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	s.PutHistory([]Killmail{km(1, 20200101, `{"hash":"a"}`), km(2, 20200101, `{"hash":"b"}`), km(3, 20200102, `{"hash":"c"}`)})
	if ids, err := s.PendingValues(10); err != nil || fmt.Sprint(ids) != "[1 2 3]" {
		t.Fatalf("pending: %v %v", ids, err)
	}
	// The live feed replaces 2 meanwhile: its copy stays.
	s.PutLive(km(2, 20200101, `{"hash":"b","totalValue":5}`), 1, 1, 2)
	_, err := s.PutComputed([]Computed{
		{ID: 1, Record: []byte(`{"killmail_id":1,"zkb":{"hash":"a","totalValue":1,"computed":true}}`)},
		{ID: 2, Record: []byte(`{"killmail_id":2,"zkb":{"hash":"b","totalValue":99,"computed":true}}`)},
	}, &ValuesState{After: 2})
	if err != nil {
		t.Fatal(err)
	}
	if rec, src := get(t, s, 1); src != SourceHistory || rec != `{"killmail_id":1,"zkb":{"hash":"a","totalValue":1,"computed":true}}` {
		t.Fatalf("1: %s %v", rec, src)
	}
	if rec, src := get(t, s, 2); src != SourceLive || rec != `{"killmail_id":2,"zkb":{"hash":"b","totalValue":5}}` {
		t.Fatalf("live copy replaced: %s %v", rec, src)
	}
	if ids, _ := s.PendingValues(10); fmt.Sprint(ids) != "[3]" {
		t.Fatalf("pending after: %v", ids)
	}
	var seen []string
	last, n, err := s.ScanRecords(0, 2, func(id int64, src Source, rec []byte) error {
		seen = append(seen, fmt.Sprintf("%d:%v", id, src))
		return nil
	})
	if err != nil || last != 2 || n != 2 || fmt.Sprint(seen) != "[1:history 2:live]" {
		t.Fatalf("scan: %v %d %d %v", seen, last, n, err)
	}
	if err := s.PutPrice(34, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if b, ok, _ := s.Price(34); !ok || len(b) != 3 {
		t.Fatalf("price: %v %v", b, ok)
	}
	if n, _ := s.PriceCount(); n != 1 {
		t.Fatalf("price count %d", n)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if st, err := s.ValuesState(); err != nil || st.After != 2 || st.Done {
		t.Fatalf("state after reopen: %+v %v", st, err)
	}
}
