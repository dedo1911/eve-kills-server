package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/stats"
)

// statKill builds a killmail on day at in system 30000142: victim
// character 1 (corp 10, alliance 100) in a Rifter, attackers 2 and 3 of
// corp 20 in a Thrasher and a Rifter, 2 with the final blow.
func statKill(t *testing.T, id int64, at string, zkb string) Killmail {
	t.Helper()
	esi := fmt.Sprintf(`{"attackers":[{"character_id":2,"corporation_id":20,"damage_done":300,"final_blow":true,"ship_type_id":16242},{"character_id":3,"corporation_id":20,"damage_done":100,"final_blow":false,"ship_type_id":587}],"killmail_id":%d,"killmail_time":%q,"solar_system_id":30000142,"victim":{"alliance_id":100,"character_id":1,"corporation_id":10,"damage_taken":400,"ship_type_id":587}}`, id, at)
	rec, err := killmail.Build([]byte(esi), []byte(zkb))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := killmail.Inspect(rec)
	return Killmail{ID: id, Day: info.Day, Record: rec}
}

func totals(t *testing.T, s *Store, kind byte, id int64) []int64 {
	t.Helper()
	v, _, err := s.StatsTotals(kind, id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestStats(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	now := time.Now().UTC()
	today := now.Format(time.RFC3339)
	s.PutHistory([]Killmail{statKill(t, 10, today, `{"hash":"a"}`)})
	s.PutLive(statKill(t, 11, today, `{"hash":"b","totalValue":1000.5,"points":7,"npc":false,"solo":false}`), 1, 1, 2)

	// [kills losses iskDestroyed iskLost damageDealt damageTaken finalBlows solo npc points]
	if got := fmt.Sprint(totals(t, s, stats.Character, 1)); got != "[0 2 0 100050 0 800 0 0 0 0]" {
		t.Fatalf("victim: %s", got)
	}
	if got := fmt.Sprint(totals(t, s, stats.Character, 2)); got != "[2 0 100050 0 600 0 2 0 0 7]" {
		t.Fatalf("attacker 2: %s", got)
	}
	// The corporation counts each killmail once, with both members' damage.
	if got := fmt.Sprint(totals(t, s, stats.Corporation, 20)); got != "[2 0 100050 0 800 0 2 0 0 7]" {
		t.Fatalf("corporation 20: %s", got)
	}
	if got := fmt.Sprint(totals(t, s, stats.Alliance, 100)); got != "[0 2 0 100050 0 800 0 0 0 0]" {
		t.Fatalf("alliance 100: %s", got)
	}
	ships, _ := s.StatsTop(stats.PrefixShips, stats.Corporation, 20, 10)
	if fmt.Sprint(ships) != "[{587 2 0 0 0} {16242 2 0 0 0}]" {
		t.Fatalf("corporation ships: %v", ships)
	}
	if lost, _ := s.StatsTop(stats.PrefixShips, stats.Character, 1, 10); fmt.Sprint(lost) != "[{587 0 2 0 0}]" {
		t.Fatalf("victim ships: %v", lost)
	}
	if sys, _ := s.StatsTop(stats.PrefixSystems, stats.Character, 3, 10); fmt.Sprint(sys) != "[{30000142 2 0 0 0}]" {
		t.Fatalf("systems: %v", sys)
	}
	if rec, _ := s.StatsRecent(stats.Character, 1, now.AddDate(0, 0, -89), now); fmt.Sprint(rec) != "[0 2 0 100050]" {
		t.Fatalf("recent: %v", rec)
	}

	// The archive's copy of 10 gets values: the totals move by the
	// difference, nothing is counted twice.
	_, err := s.PutComputed([]Computed{{ID: 10, Record: statKill(t, 10, today, `{"hash":"a","totalValue":2000,"points":3,"npc":false,"solo":true}`).Record}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(totals(t, s, stats.Character, 2)); got != "[2 0 300050 0 600 0 2 1 0 10]" {
		t.Fatalf("after values: %s", got)
	}
	// And the live feed's copy then replaces it.
	s.PutLive(statKill(t, 10, today, `{"hash":"a","totalValue":2500,"points":3,"npc":false,"solo":true}`), 3, 3, 4)
	if got := fmt.Sprint(totals(t, s, stats.Character, 1)); got != "[0 2 0 350050 0 800 0 0 0 0]" {
		t.Fatalf("after the live copy: %s", got)
	}
	// Members: what each did while in the corporation.
	if m, _ := s.StatsTop(stats.PrefixMembers, stats.Corporation, 20, 10); fmt.Sprint(m) != "[{2 2 0 350050 0} {3 2 0 350050 0}]" {
		t.Fatalf("corporation 20 members: %v", m)
	}
	if m, _ := s.StatsTop(stats.PrefixMembers, stats.Alliance, 100, 10); fmt.Sprint(m) != "[{1 0 2 0 350050}]" {
		t.Fatalf("alliance 100 members: %v", m)
	}
}

func TestStatsBackfill(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	// Two killmails stored by a version without statistics: records only.
	b := s.db.NewBatch()
	for _, k := range []Killmail{statKill(t, 10, "2020-06-01T10:00:00Z", `{"totalValue":100}`), statKill(t, 30, "2020-06-01T11:00:00Z", `{"totalValue":300}`)} {
		b.Set(killmailKey(k.ID), encodeRecord(SourceHistory, k.Record), nil)
	}
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	b.Close()
	// Stored meanwhile, before and after the backfill's position.
	s.PutHistory([]Killmail{statKill(t, 20, "2020-06-01T10:30:00Z", `{"totalValue":200}`), statKill(t, 40, "2020-06-01T12:00:00Z", `{"totalValue":400}`)})
	// 30 gets a new copy before the backfill counts it: left to the backfill.
	if _, err := s.PutComputed([]Computed{{ID: 30, Record: statKill(t, 30, "2020-06-01T11:00:00Z", `{"totalValue":333}`).Record}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := totals(t, s, stats.Character, 1); got[stats.Losses] != 2 {
		t.Fatalf("before the backfill: %v", got)
	}
	st, n, err := s.StatsBackfill(2)
	if err != nil || n != 1 || st.After != 20 || st.Done {
		t.Fatalf("first batch: %+v %d %v", st, n, err)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if st := s.StatsState(); st.After != 20 || st.Done {
		t.Fatalf("after reopen: %+v", st)
	}
	st, n, err = s.StatsBackfill(10)
	if err != nil || n != 1 || !st.Done {
		t.Fatalf("last batch: %+v %d %v", st, n, err)
	}
	got := totals(t, s, stats.Character, 1)
	if got[stats.Losses] != 4 || got[stats.ISKLost] != (100+200+333+400)*100 {
		t.Fatalf("after the backfill: %v", got)
	}
	// No mark is left, and a new killmail is counted at once.
	it, _ := s.db.NewIter(prefixBounds([]byte{prefixCounted}))
	if it.First() {
		t.Fatalf("mark left: %x", it.Key())
	}
	it.Close()
	s.PutHistory([]Killmail{statKill(t, 50, "2020-06-02T10:00:00Z", `{"totalValue":500}`)})
	if got := totals(t, s, stats.Character, 1); got[stats.Losses] != 5 {
		t.Fatalf("after done: %v", got)
	}
}
