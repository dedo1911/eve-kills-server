package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func km(id int64, day killmail.Day, zkb string) Killmail {
	return Killmail{ID: id, Day: day, Record: []byte(fmt.Sprintf(`{"killmail_id":%d,"zkb":%s}`, id, zkb))}
}

func get(t *testing.T, s *Store, id int64) (string, Source) {
	t.Helper()
	rec, src, ok, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return "", 0
	}
	return string(rec), src
}

func TestHistoryKeepsLiveCopy(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()

	if ins, err := s.PutLive(km(10, 20261124, `{"totalValue":5}`), 100, 1700000000, 101); err != nil || !ins {
		t.Fatalf("PutLive: %v %v", ins, err)
	}
	n, err := s.PutHistory([]Killmail{km(10, 20261124, `{"hash":"a"}`), km(11, 20261124, `{"hash":"b"}`), km(9, 20261123, `{}`)})
	if err != nil || n != 2 {
		t.Fatalf("PutHistory: %d %v", n, err)
	}
	if rec, src := get(t, s, 10); rec != `{"killmail_id":10,"zkb":{"totalValue":5}}` || src != SourceLive {
		t.Fatalf("live copy replaced: %s %v", rec, src)
	}
	if rec, src := get(t, s, 11); rec != `{"killmail_id":11,"zkb":{"hash":"b"}}` || src != SourceHistory {
		t.Fatalf("history copy: %s %v", rec, src)
	}
	if rec, _ := get(t, s, 12); rec != "" {
		t.Fatalf("missing killmail: %s", rec)
	}
	if s.Total() != 3 || s.Count(20261124) != 2 || s.Count(20261123) != 1 {
		t.Fatalf("counts: total %d, %v", s.Total(), s.Counts())
	}

	// A reprocessed killmail replaces the stored copy without counting twice.
	if ins, err := s.PutLive(km(11, 20261124, `{"totalValue":7}`), 105, 1700000100, 106); err != nil || ins {
		t.Fatalf("PutLive again: %v %v", ins, err)
	}
	if rec, src := get(t, s, 11); rec != `{"killmail_id":11,"zkb":{"totalValue":7}}` || src != SourceLive {
		t.Fatalf("not replaced: %s %v", rec, src)
	}
	if s.Total() != 3 {
		t.Fatalf("total %d", s.Total())
	}
}

func TestReopen(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if _, ok, _ := s.Cursor(); ok {
		t.Fatal("cursor on an empty store")
	}
	s.PutLive(km(1, 20200101, `{}`), 50, 1600000000, 51)
	s.PutHistory([]Killmail{km(2, 20200101, `{}`), km(3, 20200102, `{}`)})
	s.SetDayState(20200101, DayState{ZkillTotal: 2, Archived: 2, Inserted: 1, ImportedAt: time.Unix(1600000000, 0).UTC()})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = open(t, dir)
	defer s.Close()
	if next, ok, err := s.Cursor(); err != nil || !ok || next != 51 {
		t.Fatalf("cursor: %d %v %v", next, ok, err)
	}
	if s.Total() != 3 || s.Count(20200101) != 2 {
		t.Fatalf("counts after reopen: %d %v", s.Total(), s.Counts())
	}
	if seq, up := s.LastSequence(); seq != 50 || up != 1600000000 {
		t.Fatalf("last sequence: %d %d", seq, up)
	}
	st, ok, err := s.DayState(20200101)
	if err != nil || !ok || st.Inserted != 1 || st.ZkillTotal != 2 {
		t.Fatalf("day state: %+v %v %v", st, ok, err)
	}
	states, err := s.DayStates()
	if err != nil || len(states) != 1 {
		t.Fatalf("day states: %v %v", states, err)
	}
}

func TestScans(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	// 0x01337fff is no real date, but its key ends in 0xff like some days do.
	const ffDay killmail.Day = 0x01337fff
	s.PutHistory([]Killmail{km(5, ffDay, `{}`), km(6, ffDay, `{}`), km(7, ffDay+1, `{}`), km(1, 20000101, `{}`)})
	s.PutLive(km(6, ffDay, `{"v":1}`), 200, 10, 201)
	s.PutLive(km(8, ffDay+1, `{"v":2}`), 202, 11, 203)
	s.PutLive(km(6, ffDay, `{"v":3}`), 204, 12, 205)

	var ids []int64
	err := s.ScanIDs(1, 3, func(id int64, rec []byte) error {
		ids = append(ids, id)
		return nil
	})
	if err != nil || fmt.Sprint(ids) != "[5 6 7]" {
		t.Fatalf("ScanIDs: %v %v", ids, err)
	}

	ids = nil
	if err := s.ScanDay(ffDay, func(id int64, rec []byte) error { ids = append(ids, id); return nil }); err != nil || fmt.Sprint(ids) != "[5 6]" {
		t.Fatalf("ScanDay: %v %v", ids, err)
	}

	var got []string
	err = s.ScanFeed(200, 10, func(e FeedEntry) error {
		got = append(got, fmt.Sprintf("%d:%d:%s", e.Sequence, e.ID, e.Record))
		return nil
	})
	want := `[202:8:{"killmail_id":8,"zkb":{"v":2}} 204:6:{"killmail_id":6,"zkb":{"v":3}}]`
	if err != nil || fmt.Sprint(got) != want {
		t.Fatalf("ScanFeed: %v %v", got, err)
	}
	if seq, up := s.LastSequence(); seq != 204 || up != 12 {
		t.Fatalf("last sequence %d %d", seq, up)
	}
}

func TestChanged(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	ch := s.Changed()
	select {
	case <-ch:
		t.Fatal("closed before a write")
	default:
	}
	s.PutLive(km(1, 20200101, `{}`), 1, 1, 2)
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("not closed after PutLive")
	}
}
