package store

import (
	"fmt"
	"testing"

	"github.com/dedo1911/eve-kills-server/internal/stats"
)

func months(t *testing.T, s *Store, kind byte, id int64) string {
	t.Helper()
	m, err := s.MonthlyMonths(kind, id)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(m)
}

func TestMonthly(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	// statKill: victim 1 (corp 10, alliance 100) in a Rifter, attackers 2
	// and 3 of corp 20.
	s.PutHistory([]Killmail{statKill(t, 10, "2026-10-31T23:00:00Z", `{"hash":"a"}`)})
	s.PutLive(statKill(t, 11, "2026-11-01T01:00:00Z", `{"hash":"b","totalValue":1000.5,"points":7}`), 1, 1, 2)

	// [kills points isk losses pointsLost iskLost computed]
	if got := months(t, s, stats.Corporation, 20); got != "[{202610 [1 0 0 0 0 0 0]} {202611 [1 7 100050 0 0 0 0]}]" {
		t.Fatalf("corporation 20: %s", got)
	}
	// The value pass writes the archived one with values: moved, not added.
	rec := statKill(t, 10, "2026-10-31T23:00:00Z", `{"hash":"a","totalValue":20,"points":3,"computed":true}`).Record
	if _, err := s.PutComputed([]Computed{{ID: 10, Record: rec}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := months(t, s, stats.Character, 1); got != "[{202610 [0 0 0 1 3 2000 1]} {202611 [0 0 0 1 7 100050 0]}]" {
		t.Fatalf("victim after the value pass: %s", got)
	}
	killed, lost, err := s.ShipTypes(stats.Corporation, 20)
	if err != nil || fmt.Sprint(killed, lost) != "map[587:2] map[]" {
		t.Fatalf("corporation 20 types: %v %v %v", killed, lost, err)
	}
	killed, lost, _ = s.ShipTypes(stats.Alliance, 100)
	if fmt.Sprint(killed, lost) != "map[] map[587:2]" {
		t.Fatalf("alliance 100 types: %v %v", killed, lost)
	}

	// Another version: the monthly keys go and the backfill counts each
	// killmail once, the one stored meanwhile (12) included.
	if err := s.db.Set(keyMonthly, []byte{99}, nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if got := months(t, s, stats.Corporation, 20); got != "[]" {
		t.Fatalf("after the reset: %s", got)
	}
	if st, n, err := s.MonthlyBackfill(1); err != nil || n != 1 || st.After != 10 || st.Done {
		t.Fatalf("first step: %+v %d %v", st, n, err)
	}
	s.PutLive(statKill(t, 12, "2026-11-02T01:00:00Z", `{"hash":"c","totalValue":1,"points":1}`), 2, 1, 3)
	for {
		st, _, err := s.MonthlyBackfill(1)
		if err != nil {
			t.Fatal(err)
		}
		if st.Done {
			break
		}
	}
	if got := months(t, s, stats.Corporation, 20); got != "[{202610 [1 3 2000 0 0 0 1]} {202611 [2 8 100150 0 0 0 0]}]" {
		t.Fatalf("after the backfill: %s", got)
	}
	if n := keys(t, s, prefixMonthlyCounted); n != 0 {
		t.Fatalf("%d marks left", n)
	}
	if !s.MonthlyState().Done {
		t.Fatal("not done")
	}
}
