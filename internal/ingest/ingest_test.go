package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/intel"
	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/r2z2"
	"github.com/dedo1911/eve-kills-server/internal/stats"
	"github.com/dedo1911/eve-kills-server/internal/store"
	"github.com/dedo1911/eve-kills-server/internal/zkbprices"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func esi(id int64, at string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"attackers":[],"killmail_id":%d,"killmail_time":%q,"solar_system_id":30000142,"victim":{"ship_type_id":670}}`, id, at))
}

// fakeFeed is an R2Z2 live feed: files[seq] exists unless deleted.
type fakeFeed struct {
	mu       sync.Mutex
	files    map[int64]*r2z2.Ephemeral
	pointer  int64
	requests []int64
	onReq    func(seq int64)
	// sequenceReads counts the reads of sequence.json.
	sequenceReads int
}

func (f *fakeFeed) Sequence(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sequenceReads++
	return f.pointer, nil
}

func (f *fakeFeed) Ephemeral(ctx context.Context, seq int64) (*r2z2.Ephemeral, error) {
	f.mu.Lock()
	f.requests = append(f.requests, seq)
	e, ok := f.files[seq]
	cb := f.onReq
	f.mu.Unlock()
	if cb != nil {
		cb(seq)
	}
	if !ok {
		return nil, r2z2.ErrNotFound
	}
	return e, nil
}

func (f *fakeFeed) add(seq, id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[seq] = &r2z2.Ephemeral{
		KillmailID: id, Hash: "h" + fmt.Sprint(id), ESI: esi(id, "2026-11-25T10:00:00Z"),
		ZKB:        json.RawMessage(fmt.Sprintf(`{"hash":"h%d","totalValue":%d}`, id, seq)),
		SequenceID: seq, UploadedAt: 1795600000 + seq,
	}
	f.pointer = max(f.pointer, seq)
}

func newStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(dir, store.Options{CacheBytes: 8 << 20, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newLive(f Feed, s *store.Store, start string) *Live {
	return &Live{Feed: f, Store: s, Log: quiet, Start: start, Lookback: 1000, HoleWait: time.Millisecond}
}

// runUntil runs l until cond holds, then stops it.
func runUntil(t *testing.T, l *Live, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func cursor(t *testing.T, s *store.Store) int64 {
	t.Helper()
	n, ok, err := s.Cursor()
	if err != nil || !ok {
		t.Fatalf("cursor: %v %v", ok, err)
	}
	return n
}

func TestLiveStartsAtOldestAndResumes(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	// The feed kept 500..520; 0..499 expired.
	for seq := int64(500); seq <= 520; seq++ {
		f.add(seq, 1000+seq)
	}
	dir := t.TempDir()
	s := newStore(t, dir)
	l := newLive(f, s, "oldest")
	l.IdleWait = 6 * time.Second
	runUntil(t, l, func() bool { return s.Total() == 21 })
	if got := cursor(t, s); got != 521 {
		t.Fatalf("cursor %d, want 521", got)
	}
	rec, src, ok, _ := s.Get(1510)
	if !ok || src != store.SourceLive || string(rec) != `{"attackers":[],"killmail_id":1510,"killmail_time":"2026-11-25T10:00:00Z","solar_system_id":30000142,"victim":{"ship_type_id":670},"zkb":{"hash":"h1510","totalValue":510}}` {
		t.Fatalf("record: %s %v %v", rec, src, ok)
	}
	s.Close()

	// Restart after zKillboard published more: it resumes at 521, without
	// searching the feed again.
	for seq := int64(521); seq <= 525; seq++ {
		f.add(seq, 1000+seq)
	}
	f.requests = nil
	s = newStore(t, dir)
	defer s.Close()
	l = newLive(f, s, "oldest")
	runUntil(t, l, func() bool { return s.Total() == 26 })
	if f.requests[0] != 521 {
		t.Fatalf("first request after restart: %d", f.requests[0])
	}
}

func TestLiveSkipsHoleAndExpiry(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	f.add(10, 1)
	f.add(11, 2)
	// 12 never existed; 13 does.
	f.add(13, 3)
	s := newStore(t, t.TempDir())
	defer s.Close()
	l := newLive(f, s, "10")
	l.IdleWait = time.Millisecond
	runUntil(t, l, func() bool { return s.Total() == 3 })
	if got := cursor(t, s); got != 14 {
		t.Fatalf("cursor %d after the hole, want 14", got)
	}

	// The feed expired past the cursor: 14..399 are gone, 400.. exist.
	for seq := int64(400); seq <= 405; seq++ {
		f.add(seq, 100+seq)
	}
	runUntil(t, l, func() bool { return s.Total() == 9 })
	if got := cursor(t, s); got != 406 {
		t.Fatalf("cursor %d after the expiry, want 406", got)
	}
}

func TestLiveWaitsAtHead(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	f.add(5, 1)
	s := newStore(t, t.TempDir())
	defer s.Close()
	l := newLive(f, s, "latest")
	l.IdleWait = time.Millisecond
	l.HoleWait = time.Hour // no look past the head for a hole
	var mu sync.Mutex
	asked6 := 0
	f.onReq = func(seq int64) {
		mu.Lock()
		defer mu.Unlock()
		if seq == 6 {
			asked6++
		}
		if seq > 6 {
			t.Errorf("asked for %d past the head", seq)
		}
	}
	runUntil(t, l, func() bool { mu.Lock(); defer mu.Unlock(); return asked6 >= 5 })
	if got := cursor(t, s); got != 6 {
		t.Fatalf("cursor %d, want 6", got)
	}
}

// sequence.json is read once per start, on the first 404, however long
// the loop then waits at the head: zKillboard wants it read only at
// startup.
func TestLiveReadsSequenceOnce(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	f.add(5, 1)
	s := newStore(t, t.TempDir())
	defer s.Close()
	l := newLive(f, s, "5")
	l.IdleWait = time.Millisecond
	l.HoleWait = 5 * time.Millisecond
	var mu sync.Mutex
	asked := map[int64]int{}
	f.onReq = func(seq int64) {
		mu.Lock()
		defer mu.Unlock()
		asked[seq]++
	}
	runUntil(t, l, func() bool { mu.Lock(); defer mu.Unlock(); return asked[6] >= 100 })
	f.mu.Lock()
	reads := f.sequenceReads
	f.mu.Unlock()
	if reads != 1 {
		t.Fatalf("%d reads of sequence.json over 100 404s at the head, want 1", reads)
	}
	mu.Lock()
	probes := asked[7]
	mu.Unlock()
	if probes == 0 || probes > 100/5 {
		t.Fatalf("looked for a hole at 7 %d times", probes)
	}
}

// A hole at the head is skipped once it has stayed missing for HoleWait,
// by looking past it, without reading sequence.json again.
func TestLiveSkipsHoleAtHead(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	f.add(5, 1)
	s := newStore(t, t.TempDir())
	defer s.Close()
	l := newLive(f, s, "5")
	l.IdleWait = time.Millisecond
	l.HoleWait = 200 * time.Millisecond
	var mu sync.Mutex
	asked6 := 0
	f.onReq = func(seq int64) {
		mu.Lock()
		asked6 += map[bool]int{true: 1}[seq == 6]
		publish := asked6 == 3
		mu.Unlock()
		if publish && seq == 6 {
			// 6 is never published; 7 and 8 are.
			f.add(7, 2)
			f.add(8, 3)
		}
	}
	begin := time.Now()
	runUntil(t, l, func() bool { return s.Total() == 3 })
	if got := cursor(t, s); got != 9 {
		t.Fatalf("cursor %d after the hole, want 9", got)
	}
	if waited := time.Since(begin); waited < l.HoleWait {
		t.Fatalf("skipped the hole after %v, before HoleWait", waited)
	}
	f.mu.Lock()
	reads := f.sequenceReads
	f.mu.Unlock()
	if reads != 1 {
		t.Fatalf("%d reads of sequence.json, want 1", reads)
	}
}

// A file past next can land before next itself: the loop asks for next
// again before skipping it.
func TestLiveHoleProbeAsksNextAgain(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	f.add(5, 1)
	for seq := int64(7); seq <= 20; seq++ {
		f.add(seq, 100+seq)
	}
	s := newStore(t, t.TempDir())
	defer s.Close()
	l := newLive(f, s, "5")
	l.IdleWait = time.Millisecond
	l.HoleWait = 20 * time.Millisecond
	// The pointer read at the first 404 says 5, so 6 is the head.
	f.mu.Lock()
	f.pointer = 5
	f.mu.Unlock()
	var once sync.Once
	f.onReq = func(seq int64) {
		if seq > 6 {
			// The look past 6 finds a file; 6 lands right after.
			once.Do(func() { f.add(6, 2) })
		}
	}
	runUntil(t, l, func() bool { return s.Total() == 16 })
	if _, _, ok, _ := s.Get(2); !ok {
		t.Fatal("6 was skipped although it landed")
	}
}

func TestLiveReprocessedKillmail(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	f.add(1, 77)
	f.add(2, 77) // the same killmail sent again
	s := newStore(t, t.TempDir())
	defer s.Close()
	l := newLive(f, s, "1")
	l.IdleWait = time.Millisecond
	runUntil(t, l, func() bool { seq, _ := s.LastSequence(); return seq == 2 })
	rec, _, _, _ := s.Get(77)
	if s.Total() != 1 || !json.Valid(rec) || !strings.HasSuffix(string(rec), `"totalValue":2}}`) {
		t.Fatalf("total %d, record %s", s.Total(), rec)
	}
}

func TestBackfill(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	// R2Z2 still has 500..520 when the server first starts.
	for seq := int64(500); seq <= 520; seq++ {
		f.add(seq, 1000+seq)
	}
	// 510 was sent again at 521, the head when the server first starts:
	// the live copy wins over the backfill's.
	s := newStore(t, t.TempDir())
	defer s.Close()
	l := newLive(f, s, "latest")
	l.IdleWait = time.Millisecond
	f.add(521, 1510)
	runUntil(t, l, func() bool { seq, _ := s.LastSequence(); return seq == 521 })
	// Live started at the head, 521; Backfill gets what came before.
	if next, end, ok, _ := s.Backfill(); !ok || next != 0 || end != 521 {
		t.Fatalf("backfill range %d..%d %v", next, end, ok)
	}

	b := &Backfill{Feed: f, Store: s, Log: quiet, Lookback: 1000, Poll: time.Millisecond}
	if err := b.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if next, end, _, _ := s.Backfill(); next != 521 || end != 521 {
		t.Fatalf("backfill cursor %d..%d", next, end)
	}
	if s.Total() != 21 {
		t.Fatalf("total %d", s.Total())
	}
	rec, _, _, _ := s.Get(1510)
	if !strings.HasSuffix(string(rec), `"totalValue":521}}`) {
		t.Fatalf("backfill replaced the live copy: %s", rec)
	}
	var seqs []int64
	s.ScanFeed(0, 100, func(e store.FeedEntry) error { seqs = append(seqs, e.Sequence); return nil })
	if len(seqs) != 22 || seqs[0] != 500 || seqs[21] != 521 {
		t.Fatalf("feed %v", seqs)
	}
	// Done: a second run does nothing.
	f.requests = nil
	if err := b.Run(context.Background()); err != nil || len(f.requests) != 0 {
		t.Fatalf("second run asked %v (%v)", f.requests, err)
	}
}

func TestBackfillSkipsExpired(t *testing.T) {
	f := &fakeFeed{files: map[int64]*r2z2.Ephemeral{}}
	for seq := int64(100); seq <= 200; seq++ {
		f.add(seq, seq)
	}
	s := newStore(t, t.TempDir())
	defer s.Close()
	s.SetBackfill(100, 201)
	s.SetCursor(201)
	// Files expired while the backfill was down: 100..149 are gone.
	for seq := int64(100); seq < 150; seq++ {
		delete(f.files, seq)
	}
	b := &Backfill{Feed: f, Store: s, Log: quiet, Lookback: 1000}
	if err := b.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Total() != 51 {
		t.Fatalf("total %d, want 51 (150..200)", s.Total())
	}
	if len(f.requests) > 51+expiredRun+10 {
		t.Fatalf("%d requests for 51 files", len(f.requests))
	}
}

func TestBackfillWithoutRange(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	s.SetCursor(5) // started with LIVE_START=oldest: no backfill, ever
	b := &Backfill{Feed: &fakeFeed{}, Store: s, Log: quiet, Poll: time.Hour}
	done := make(chan error)
	go func() { done <- b.Run(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waits for a range that never comes")
	}
}

// fakeArchive is R2Z2's /history.
type fakeArchive struct {
	totals map[killmail.Day]int
	raw    map[killmail.Day]map[int64]json.RawMessage
	fail   map[killmail.Day]bool
	reads  []killmail.Day
}

func (a *fakeArchive) Totals(ctx context.Context) (map[killmail.Day]int, error) { return a.totals, nil }

func (a *fakeArchive) Hashes(ctx context.Context, day killmail.Day) (map[int64]string, error) {
	raw, ok := a.raw[day]
	if !ok {
		return nil, r2z2.ErrNotFound
	}
	out := map[int64]string{}
	for id := range raw {
		out[id] = fmt.Sprintf("hash%d", id)
	}
	return out, nil
}

func (a *fakeArchive) Raw(ctx context.Context, day killmail.Day, fn func(int64, json.RawMessage) error) error {
	a.reads = append(a.reads, day)
	if a.fail[day] {
		return fmt.Errorf("HTTP 502")
	}
	raw, ok := a.raw[day]
	if !ok {
		return r2z2.ErrNotFound
	}
	for id, e := range raw {
		if err := fn(id, e); err != nil {
			return err
		}
	}
	return nil
}

func TestHistory(t *testing.T) {
	a := &fakeArchive{
		totals: map[killmail.Day]int{20261122: 2, 20261123: 1, 20261124: 1, 20261125: 5, 20070101: 1},
		raw: map[killmail.Day]map[int64]json.RawMessage{
			20261122: {1: esi(1, "2026-11-22T01:00:00Z"), 2: esi(2, "2026-11-22T02:00:00Z")},
			20261123: {3: esi(3, "2026-11-23T01:00:00Z")},
			20261124: {4: esi(4, "2026-11-24T01:00:00Z"), 5: json.RawMessage(`{"killmail_id":5}`)},
		},
		fail: map[killmail.Day]bool{},
	}
	s := newStore(t, t.TempDir())
	defer s.Close()
	// Killmail 3 came in from the live feed first, with zKillboard's values.
	rec, _ := killmail.Build(esi(3, "2026-11-23T01:00:00Z"), []byte(`{"hash":"x","totalValue":9}`))
	s.PutLive(store.Killmail{ID: 3, Day: 20261123, Record: rec}, 1, 1, 2)

	h := &History{Archive: a, Store: s, Log: quiet, Now: func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }}
	if err := h.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Today (20261125) is left for tomorrow; newest first.
	if fmt.Sprint(a.reads) != "[20261124 20261123 20261122 20070101]" {
		t.Fatalf("reads %v", a.reads)
	}
	if s.Total() != 4 {
		t.Fatalf("total %d", s.Total())
	}
	got, src, _, _ := s.Get(1)
	if src != store.SourceHistory || string(got) != `{"attackers":[],"killmail_id":1,"killmail_time":"2026-11-22T01:00:00Z","solar_system_id":30000142,"victim":{"ship_type_id":670},"zkb":{"hash":"hash1"}}` {
		t.Fatalf("history record %s %v", got, src)
	}
	if got, src, _, _ := s.Get(3); src != store.SourceLive || string(got) != string(rec) {
		t.Fatalf("live copy replaced: %s", got)
	}
	st, _, _ := s.DayState(20261124)
	if st.ZkillTotal != 1 || st.Archived != 1 || st.Inserted != 1 {
		t.Fatalf("day state %+v (the invalid killmail is not archived)", st)
	}
	if st, _, _ := s.DayState(20070101); !st.Missing {
		t.Fatalf("missing day %+v", st)
	}

	if _, ok, _ := s.HistorySynced(); !ok {
		t.Fatal("finished pass not recorded")
	}

	// Nothing changed: nothing is read again.
	a.reads = nil
	if err := h.Sync(context.Background()); err != nil || len(a.reads) != 0 {
		t.Fatalf("second pass read %v (%v)", a.reads, err)
	}

	// A late killmail for 20261122: only that day is imported again. A
	// failing day stops the pass and is retried on the next.
	a.totals[20261122] = 3
	a.raw[20261122][6] = esi(6, "2026-11-22T03:00:00Z")
	a.totals[20261121] = 1
	a.raw[20261121] = map[int64]json.RawMessage{7: esi(7, "2026-11-21T03:00:00Z")}
	a.fail[20261121] = true
	a.reads = nil
	if err := h.Sync(context.Background()); err == nil {
		t.Fatal("no error from the failing day")
	}
	if fmt.Sprint(a.reads) != "[20261122 20261121]" || s.Count(20261122) != 3 {
		t.Fatalf("reads %v, count %d", a.reads, s.Count(20261122))
	}
	a.fail[20261121] = false
	a.reads = nil
	if err := h.Sync(context.Background()); err != nil || fmt.Sprint(a.reads) != "[20261121]" {
		t.Fatalf("retry read %v (%v)", a.reads, err)
	}
	if s.Total() != 6 {
		t.Fatalf("total %d", s.Total())
	}
}

func TestIndexer(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	var kms []store.Killmail
	for i := int64(1); i <= 5; i++ {
		raw := json.RawMessage(fmt.Sprintf(`{"attackers":[{"character_id":7}],"killmail_id":%d,"killmail_time":"2026-11-24T10:00:00Z","victim":{"character_id":%d}}`, i, 100+i))
		rec, _ := killmail.Build(raw, []byte(`{}`))
		kms = append(kms, store.Killmail{ID: i, Day: 20261124, Record: rec})
	}
	s.PutHistory(kms)
	m := NewMetrics(nil)
	x := &Indexer{Store: s, Log: quiet, Batch: 2, Metrics: m}
	if err := x.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.IndexComplete() {
		t.Fatal("not complete")
	}
	per, _, err := s.CountIndex(store.IndexQuery{Kind: store.Character, IDs: []int64{7}})
	if err != nil || per[7].Kills != 5 {
		t.Fatalf("counts: %v %v", per, err)
	}
	// Done: the next start does nothing.
	if err := x.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The search index has its own walk.
	if s.SearchIndexComplete() {
		t.Fatal("search index complete before its backfill")
	}
	sx := &Indexer{Store: s, Log: quiet, Batch: 2, Metrics: m, Search: true}
	if err := sx.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.SearchIndexComplete() {
		t.Fatal("search index not complete")
	}
}

func TestMetricsStartAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	NewMetrics(reg)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				got[f.GetName()+"/"+l.GetValue()] = m.GetCounter().GetValue() == 0
			}
		}
	}
	for _, want := range []string{
		"evekills_live_skipped_sequences_total/hole",
		"evekills_live_skipped_sequences_total/expired",
		"evekills_live_skipped_sequences_total/invalid",
		"evekills_live_killmails_total/new",
		"evekills_history_days_total/failed",
		"evekills_history_killmails_total/known",
		"evekills_backfill_killmails_total/stored",
	} {
		if zero, ok := got[want]; !ok || !zero {
			t.Errorf("%s: present %v at zero %v", want, ok, zero)
		}
	}
	prices := counts(t, reg)
	for _, source := range []string{"value", "live", "walk"} {
		for _, result := range []string{"written", "missing", "failed", "kept"} {
			if n, ok := prices[source+"/"+result]; !ok || n != 0 {
				t.Errorf("evekills_killmail_prices_total %s/%s: present %v value %v", source, result, ok, n)
			}
		}
	}
}

func TestValuer(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	var priceCalls atomic.Int32
	zkb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		priceCalls.Add(1)
		var id int
		fmt.Sscanf(r.URL.Path, "/api/prices/%d/", &id)
		// Every type costs its ID in ISK, every day of 2020.
		var b strings.Builder
		b.WriteString(`{"typeID":` + strconv.Itoa(id))
		for d := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC); d.Year() == 2020; d = d.AddDate(0, 0, 1) {
			fmt.Fprintf(&b, `,%q:%d`, d.Format("2006-01-02"), id)
		}
		fmt.Fprintf(&b, `,"currentPrice":%d}`, id)
		w.Write([]byte(b.String()))
	}))
	defer zkb.Close()
	sde := &zkbvalue.SDE{Types: map[int32]zkbvalue.TypeInfo{587: {Group: 25, Category: 6}, 2873: {Group: 55, Category: 7}}}
	rec := func(id int64, at, zkbJSON string) store.Killmail {
		esi := fmt.Sprintf(`{"attackers":[],"killmail_id":%d,"killmail_time":%q,"victim":{"items":[{"flag":27,"item_type_id":2873,"quantity_destroyed":2,"singleton":0}],"ship_type_id":587}}`, id, at)
		r, err := killmail.Build([]byte(esi), []byte(zkbJSON))
		if err != nil {
			t.Fatal(err)
		}
		return store.Killmail{ID: id, Day: 20200601, Record: r}
	}
	s.PutHistory([]store.Killmail{rec(10, "2020-06-01T10:00:00Z", `{"hash":"a"}`), rec(11, "2020-06-01T11:00:00Z", `{"hash":"b"}`)})
	s.PutLive(rec(12, "2020-06-01T12:00:00Z", `{"hash":"c","totalValue":7}`), 1, 1, 2)
	// Stored before the value pass existed: no pending mark, only the walk finds it.
	s.PutHistory([]store.Killmail{rec(13, "2020-06-01T13:00:00Z", `{"hash":"d"}`)})
	if _, err := s.PutComputed([]store.Computed{{ID: 13}}, nil); err != nil { // drops the mark only
		t.Fatal(err)
	}

	m := NewMetrics(nil)
	v := &Valuer{
		Store:   s,
		Prices:  &zkbprices.Client{BaseURL: zkb.URL, HTTP: zkb.Client(), UserAgent: "test"},
		LoadSDE: func(context.Context) (*zkbvalue.SDE, error) { return sde, nil },
		Log:     quiet, Metrics: m, Batch: 1, Idle: time.Hour,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- v.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := s.ValuesState()
		if st.Done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("walk not done")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Ship 587 + two modules at 2873 each.
	// Killmail 10 is older than any totalDroppableValue.
	want := `"zkb":{"hash":"a","fittedValue":6333,"droppedValue":0,"destroyedValue":6333,"totalValue":6333,"points":1,"npc":true,"solo":false,"awox":false,"computed":true}}`
	if got, src := getRec(t, s, 10); src != store.SourceHistory || !strings.HasSuffix(got, want) {
		t.Fatalf("killmail 10: %s %v", got, src)
	}
	if got, _ := getRec(t, s, 11); !strings.Contains(got, `"hash":"b","fittedValue":6333`) {
		t.Fatalf("killmail 11: %s", got)
	}
	if got, _ := getRec(t, s, 13); !strings.Contains(got, `"hash":"d","fittedValue":6333`) {
		t.Fatalf("killmail 13, found only by the walk: %s", got)
	}
	if got, src := getRec(t, s, 12); src != store.SourceLive || !strings.HasSuffix(got, `"zkb":{"hash":"c","totalValue":7}}`) {
		t.Fatalf("live killmail touched: %s %v", got, src)
	}
	// Two types, fetched once each and stored.
	if n, _ := s.PriceCount(); n != 2 || priceCalls.Load() != 2 {
		t.Fatalf("prices: %d stored, %d requests", n, priceCalls.Load())
	}
	if ids, _ := s.PendingValues(10); len(ids) != 0 {
		t.Fatalf("pending left: %v", ids)
	}
}

func getRec(t *testing.T, s *store.Store, id int64) (string, store.Source) {
	t.Helper()
	rec, src, ok, err := s.Get(id)
	if err != nil || !ok {
		t.Fatalf("get %d: %v %v", id, ok, err)
	}
	return string(rec), src
}

func TestStatsFillWaitsForReady(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	ready := atomic.Bool{}
	f := &StatsFill{Store: s, Log: quiet, Ready: ready.Load}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	if s.StatsState().Done {
		t.Fatal("ran before ready")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ready.Store(true)
	ctx, cancel = context.WithCancel(context.Background())
	go func() { done <- f.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for !s.StatsState().Done {
		if time.Now().After(deadline) {
			t.Fatal("not done")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestIntelFill(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	today := time.Now().UTC().Format(time.RFC3339)
	var kms []store.Killmail
	for i := int64(1); i <= 5; i++ {
		raw := json.RawMessage(fmt.Sprintf(`{"attackers":[{"character_id":7,"ship_type_id":587}],"killmail_id":%d,"killmail_time":%q,"victim":{"character_id":%d,"ship_type_id":587}}`, i, today, 100+i))
		rec, _ := killmail.Build(raw, []byte(`{}`))
		info, _ := killmail.Inspect(rec)
		kms = append(kms, store.Killmail{ID: i, Day: info.Day, Record: rec})
	}
	s.PutHistory(kms)
	reg := prometheus.NewRegistry()
	f := &IntelFill{Store: s, Log: quiet, Batch: 2, Metrics: NewMetrics(reg)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for metric(t, reg, "evekills_intel_expiry_timestamp_seconds") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no expiry pass")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !s.IntelState().Done || metric(t, reg, "evekills_intel_complete") != 1 {
		t.Fatal("not done")
	}
	// Stored after the start, all five were counted as they came.
	if n := metric(t, reg, "evekills_intel_backfill_killmails_total"); n != 0 {
		t.Fatalf("backfill counted %v", n)
	}
	p, err := s.Intel(7, 0)
	if err != nil || p.Counts[intel.Kills] != 5 {
		t.Fatalf("intel: %v %v", p.Counts, err)
	}
}

// metric reads a gauge or counter without labels.
func metric(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == name {
			m := f.GetMetric()[0]
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue()
			}
			return m.GetCounter().GetValue()
		}
	}
	t.Fatalf("no metric %s", name)
	return 0
}

func TestMonthlyFill(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	ready := atomic.Bool{}
	reg := prometheus.NewRegistry()
	f := &MonthlyFill{Store: s, Log: quiet, Ready: ready.Load, Metrics: NewMetrics(reg)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	if s.MonthlyState().Done {
		t.Fatal("ran before ready")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ready.Store(true)
	if err := f.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.MonthlyState().Done || metric(t, reg, "evekills_monthly_complete") != 1 {
		t.Fatal("not done")
	}
}

func TestActivityFill(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	now := time.Now().UTC()
	var kms []store.Killmail
	for i := int64(1); i <= 5; i++ {
		raw := json.RawMessage(fmt.Sprintf(`{"attackers":[{"character_id":7,"ship_type_id":587}],"killmail_id":%d,"killmail_time":%q,"solar_system_id":30000142,"victim":{"character_id":%d,"ship_type_id":587}}`, i, now.Format(time.RFC3339), 100+i))
		rec, _ := killmail.Build(raw, []byte(`{}`))
		info, _ := killmail.Inspect(rec)
		kms = append(kms, store.Killmail{ID: i, Day: info.Day, Record: rec})
	}
	s.PutHistory(kms)
	reg := prometheus.NewRegistry()
	f := &ActivityFill{Store: s, Log: quiet, Batch: 2, Metrics: NewMetrics(reg)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for metric(t, reg, "evekills_activity_expiry_timestamp_seconds") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no expiry pass")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !s.ActivityState().Done || metric(t, reg, "evekills_activity_complete") != 1 {
		t.Fatal("not done")
	}
	// Stored after the start, all five were counted as they came.
	if n := metric(t, reg, "evekills_activity_backfill_killmails_total"); n != 0 {
		t.Fatalf("backfill counted %v", n)
	}
	days, err := s.Activity(stats.System, []int64{30000142}, killmail.DayOf(now), killmail.DayOf(now))
	if err != nil || len(days) != 1 || days[0].Values[now.Hour()] != 5 {
		t.Fatalf("activity: %v %v", days, err)
	}
}
