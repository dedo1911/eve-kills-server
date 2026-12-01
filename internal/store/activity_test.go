package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/stats"
)

func activityOf(t *testing.T, s *Store, kind byte, id int64) string {
	t.Helper()
	days, err := s.Activity(kind, []int64{id}, stats.ActivityFrom(time.Now()), killmail.DayOf(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	// Day offsets from today, with the non-zero fields: hour:count, L, D, M.
	out := ""
	for _, d := range days {
		out += "[" + fmt.Sprint(int(time.Since(d.Day.Time()).Hours()/24))
		for i, x := range d.Values {
			if x != 0 {
				out += fmt.Sprintf(" %d=%d", i, x)
			}
		}
		out += "]"
	}
	return out
}

func TestActivity(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	now := time.Now().UTC()
	at := func(daysAgo, hour int) time.Time {
		d := now.AddDate(0, 0, -daysAgo)
		return time.Date(d.Year(), d.Month(), d.Day(), hour, 15, 0, 0, time.UTC)
	}
	// intelKill: victim character 1 (corp 10), attacker character 2 (corp
	// 20, alliance 200), in Jita.
	s.PutLive(intelKill(t, 10, at(2, 3), 587, 16242, 100), 1, 1, 2)
	s.PutHistory([]Killmail{
		intelKill(t, 9, at(3, 22), 587, 587, 0),
		intelKill(t, 8, at(100, 5), 587, 587, 0), // too old to keep
	})
	if s.ActivityStored() != 2 {
		t.Fatalf("stored: %d", s.ActivityStored())
	}
	// Rows are days ago, then field=sum: hour 3 and 22 kills, 24 losses,
	// 25 ISK destroyed, 26 ISK lost, in cents.
	if got := activityOf(t, s, stats.Character, 2); got != "[3 22=1][2 3=1 25=10000]" {
		t.Fatalf("attacker: %s", got)
	}
	if got := activityOf(t, s, stats.Character, 1); got != "[3 24=1][2 24=1 26=10000]" {
		t.Fatalf("victim: %s", got)
	}
	if got := activityOf(t, s, stats.System, 30000142); got != "[3 22=1][2 3=1 25=10000]" {
		t.Fatalf("system: %s", got)
	}
	// Ship 587 flew and died on killmail 9: a kill and a loss in one.
	if got := activityOf(t, s, stats.ShipType, 587); got != "[3 22=1 24=1][2 24=1 26=10000]" {
		t.Fatalf("ship: %s", got)
	}
	if got := activityOf(t, s, stats.ShipType, 16242); got != "[2 3=1 25=10000]" {
		t.Fatalf("attacker ship: %s", got)
	}

	// The value pass writes the archived one with values: moved, not added.
	old := intelKill(t, 9, at(3, 22), 587, 587, 0)
	rec := intelKill(t, 9, at(3, 22), 587, 587, 20).Record
	if _, err := s.PutComputed([]Computed{{ID: old.ID, Record: rec}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := activityOf(t, s, stats.Character, 2); got != "[3 22=1 25=2000][2 3=1 25=10000]" {
		t.Fatalf("attacker after the value pass: %s", got)
	}
	// So does the live feed's newer copy of killmail 10.
	s.PutLive(intelKill(t, 10, at(2, 3), 587, 16242, 300), 2, 2, 3)
	if got := activityOf(t, s, stats.Character, 1); got != "[3 24=1 26=2000][2 24=1 26=30000]" {
		t.Fatalf("victim after the live copy: %s", got)
	}

	// Another version: the keys go, and the backfill counts the days kept
	// once each, killmail 11 (stored meanwhile) included.
	if err := s.db.Set(keyActivity, []byte{99}, nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, dir)
	defer s.Close()
	if got := activityOf(t, s, stats.Character, 2); got != "" {
		t.Fatalf("after the reset: %s", got)
	}
	s.PutLive(intelKill(t, 11, at(1, 23), 587, 587, 0), 3, 3, 4)
	// Killmail 11 is past the position (day 0 of the walk): marked, and
	// counted once.
	if got := activityOf(t, s, stats.Character, 2); got != "[1 23=1]" {
		t.Fatalf("stored ahead of the backfill: %s", got)
	}
	// A new copy of an uncounted killmail adds nothing: the backfill reads
	// its current record.
	s.PutLive(intelKill(t, 10, at(2, 3), 587, 16242, 300), 4, 4, 5)
	if got := activityOf(t, s, stats.Character, 2); got != "[1 23=1]" {
		t.Fatalf("replaced ahead of the backfill: %s", got)
	}
	st, n, err := s.ActivityBackfill(1)
	if err != nil || n != 1 || st.Done || st.After != 9 {
		t.Fatalf("first step: %+v %d %v", st, n, err)
	}
	for !st.Done {
		if st, _, err = s.ActivityBackfill(1); err != nil {
			t.Fatal(err)
		}
	}
	if got := activityOf(t, s, stats.Character, 2); got != "[3 22=1 25=2000][2 3=1 25=30000][1 23=1]" {
		t.Fatalf("after the backfill: %s", got)
	}
	if _, closer, err := s.db.Get(activityCountedKey(11)); err == nil {
		closer.Close()
		t.Fatal("the mark of killmail 11 stayed")
	}
	// Stored after the backfill: counted at once, without a mark.
	s.PutLive(intelKill(t, 12, at(0, 0), 587, 587, 0), 5, 5, 6)
	if got := activityOf(t, s, stats.Character, 2); got != "[3 22=1 25=2000][2 3=1 25=30000][1 23=1][0 0=1]" {
		t.Fatalf("after: %s", got)
	}

	// The expiry drops the days before the 92 kept: 91 days on, the
	// killmails of 3, 2 and 1 days ago are out and today's stays.
	n, err = s.ActivityExpire(now.AddDate(0, 0, 91))
	if err != nil || n == 0 {
		t.Fatalf("expire: %d %v", n, err)
	}
	if got := activityOf(t, s, stats.Character, 2); got != "[0 0=1]" {
		t.Fatalf("after the expiry: %s", got)
	}
}
