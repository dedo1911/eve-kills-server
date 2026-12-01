package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/intel"
	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// intelKill builds a killmail in Jita at at: victim character 1 (corp 10)
// in victimShip, attacker character 2 (corp 20, alliance 200) in
// attackerShip, worth value.
func intelKill(t *testing.T, id int64, at time.Time, victimShip, attackerShip int64, value float64) Killmail {
	t.Helper()
	esi := fmt.Sprintf(`{"attackers":[{"character_id":2,"corporation_id":20,"alliance_id":200,"damage_done":100,"final_blow":true,"ship_type_id":%d}],"killmail_id":%d,"killmail_time":%q,"solar_system_id":30000142,"victim":{"character_id":1,"corporation_id":10,"damage_taken":100,"ship_type_id":%d}}`,
		attackerShip, id, at.UTC().Format(time.RFC3339), victimShip)
	rec, err := killmail.Build([]byte(esi), []byte(fmt.Sprintf(`{"hash":"h%d","totalValue":%v}`, id, value)))
	if err != nil {
		t.Fatal(err)
	}
	info, err := killmail.Inspect(rec)
	if err != nil {
		t.Fatal(err)
	}
	return Killmail{ID: id, Day: info.Day, Record: rec}
}

func intelOf(t *testing.T, s *Store, char int64) IntelPilot {
	t.Helper()
	p, err := s.Intel(char, intel.WindowStart(time.Now(), intel.MaxDays))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func count(p IntelPilot, field int) int64 { return p.Counts[field] }

func backfillAll(t *testing.T, s *Store) {
	t.Helper()
	for {
		st, _, err := s.IntelBackfill(1)
		if err != nil {
			t.Fatal(err)
		}
		if st.Done {
			return
		}
	}
}

func TestIntelStored(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	now := time.Now().UTC()
	// A killmail of today from the feed, one of yesterday from the
	// archive, one too old to be kept.
	s.PutLive(intelKill(t, 10, now.Add(-time.Minute), 587, 16242, 100e6), 1, 1, 2)
	s.PutHistory([]Killmail{
		intelKill(t, 9, now.AddDate(0, 0, -1), 587, 587, 0),
		intelKill(t, 8, now.AddDate(0, 0, -100), 587, 587, 0),
	})
	if s.IntelStored() != 2 {
		t.Fatalf("stored: %d", s.IntelStored())
	}

	p2 := intelOf(t, s, 2)
	if count(p2, intel.Kills) != 2 || count(p2, intel.Solo) != 2 || count(p2, intel.Highsec) != 2 {
		t.Fatalf("attacker: %v", p2.Counts)
	}
	if fmt.Sprint(p2.Ships) != "[{587 1 0} {16242 1 0}]" {
		t.Fatalf("attacker ships: %v", p2.Ships)
	}
	if fmt.Sprint(p2.Targets) != "[{2 10 2}]" {
		t.Fatalf("targets: %v", p2.Targets)
	}
	if l := p2.Last[16242]; l.UsedID != 10 || l.LostID != 0 {
		t.Fatalf("last 16242: %+v", l)
	}
	if l := p2.Last[587]; l.UsedID != 9 {
		t.Fatalf("last 587: %+v", l)
	}
	p1 := intelOf(t, s, 1)
	// The archived one has no value yet: cheap until the value pass.
	if count(p1, intel.Losses) != 2 || count(p1, intel.CheapDeaths) != 1 {
		t.Fatalf("victim: %v", p1.Counts)
	}
	if l := p1.Last[587]; l.LostID != 10 || l.UsedID != 0 {
		t.Fatalf("victim last: %+v", l)
	}

	// The value pass writes the archived one with 200M: no longer cheap.
	rec := intelKill(t, 9, now.AddDate(0, 0, -1), 587, 587, 200e6).Record
	if _, err := s.PutComputed([]Computed{{ID: 9, Record: rec}}, nil); err != nil {
		t.Fatal(err)
	}
	if p1 = intelOf(t, s, 1); count(p1, intel.Losses) != 2 || count(p1, intel.CheapDeaths) != 0 {
		t.Fatalf("after the value pass: %v", p1.Counts)
	}
	// The feed sends today's again, now cheap: moved, not added.
	s.PutLive(intelKill(t, 10, now.Add(-time.Minute), 587, 16242, 1e6), 2, 1, 3)
	if p1 = intelOf(t, s, 1); count(p1, intel.Losses) != 2 || count(p1, intel.CheapDeaths) != 1 {
		t.Fatalf("after the feed's new copy: %v", p1.Counts)
	}

	// The backfill passes the marked ones without counting them again.
	backfillAll(t, s)
	if p2 = intelOf(t, s, 2); count(p2, intel.Kills) != 2 {
		t.Fatalf("after the backfill: %v", p2.Counts)
	}
	if n := keys(t, s, prefixIntelCounted); n != 0 {
		t.Fatalf("%d marks left", n)
	}
	// A window of one day leaves yesterday's out, but not today's.
	p, err := s.Intel(2, intel.WindowStart(now, 0))
	if err != nil || p.Counts[intel.Kills] != 1 {
		t.Fatalf("today: %v %v", p.Counts, err)
	}
}

func keys(t *testing.T, s *Store, prefix byte) int {
	t.Helper()
	it, err := s.db.NewIter(prefixBounds([]byte{prefix}))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	n := 0
	for it.First(); it.Valid(); it.Next() {
		n++
	}
	return n
}

func TestIntelBackfill(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	now := time.Now().UTC()
	s.PutHistory([]Killmail{
		intelKill(t, 20, now.AddDate(0, 0, -30), 587, 587, 0),
		intelKill(t, 21, now.AddDate(0, 0, -20), 587, 587, 0),
		intelKill(t, 22, now.AddDate(0, 0, -95), 587, 587, 0),
	})
	// A layout from another version: the keys go, the backfill starts over.
	if err := s.db.Set(keyIntel, []byte{99}, nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, dir)
	if st := s.IntelState(); st.Done || st.Day != 0 {
		t.Fatalf("state after the reset: %+v", st)
	}
	for _, p := range intel.Prefixes {
		if n := keys(t, s, p); n != 0 {
			t.Fatalf("%d %c keys after the reset", n, p)
		}
	}

	// One step counts the oldest kept day (95 days ago is not kept).
	st, n, err := s.IntelBackfill(1)
	if err != nil || n != 1 || st.Done || st.After != 20 {
		t.Fatalf("first step: %+v %d %v", st, n, err)
	}
	// Stored meanwhile, ahead of the position: counted now, marked.
	s.PutLive(intelKill(t, 23, now, 587, 587, 0), 1, 1, 2)
	// 21, not counted yet, comes again from the feed: left to the backfill,
	// which counts the copy it finds, worth 300M.
	s.PutLive(intelKill(t, 21, now.AddDate(0, 0, -20), 587, 587, 300e6), 2, 1, 3)
	if p := intelOf(t, s, 1); count(p, intel.Losses) != 2 {
		t.Fatalf("before the backfill reaches 21: %v", p.Counts)
	}
	backfillAll(t, s)
	p := intelOf(t, s, 1)
	if count(p, intel.Losses) != 3 || count(p, intel.CheapDeaths) != 2 {
		t.Fatalf("after the backfill: %v", p.Counts)
	}
	if l := p.Last[587]; l.LostID != 23 {
		t.Fatalf("last loss: %+v", l)
	}
	if n := keys(t, s, prefixIntelCounted); n != 0 {
		t.Fatalf("%d marks left", n)
	}
	// Done survives a restart.
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if !s.IntelState().Done {
		t.Fatal("not done after a restart")
	}
}

func TestIntelExpire(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	now := time.Now().UTC()
	s.PutHistory([]Killmail{
		intelKill(t, 30, now.AddDate(0, 0, -80), 11176, 587, 0), // a Crow lost 80 days ago
		intelKill(t, 31, now.AddDate(0, 0, -80), 587, 17703, 0), // an Imperial Navy Slicer flown 80 days ago
		intelKill(t, 32, now, 587, 587, 0),
	})
	if n, err := s.IntelExpire(now); err != nil || n != 0 {
		t.Fatalf("nothing to drop yet: %d %v", n, err)
	}
	// Twenty days on, the day 80 days ago falls out: a j key per
	// character, four l keys (1 lost a Crow and a Rifter, 2 flew a Rifter
	// and a Slicer), the attacker's o key, and the L values of the Crow and
	// the Slicer. The Rifters were used and lost today.
	later := now.AddDate(0, 0, 20)
	n, err := s.IntelExpire(later)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2+4+1+2 {
		t.Fatalf("dropped %d keys", n)
	}
	p, err := s.Intel(1, 0)
	if err != nil || count(p, intel.Losses) != 1 || fmt.Sprint(p.Ships) != "[{587 0 1}]" {
		t.Fatalf("victim after the expiry: %v %v %v", p.Counts, p.Ships, err)
	}
	if _, ok := p.Last[11176]; ok {
		t.Fatal("the Crow's last loss is still there")
	}
	if n := keys(t, s, intel.PrefixLast); n != 2 {
		t.Fatalf("%d L keys left", n)
	}
}
