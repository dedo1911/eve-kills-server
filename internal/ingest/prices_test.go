package ingest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
	"github.com/dedo1911/eve-kills-server/internal/zkbprices"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

// fakePrices is zKillboard's price API where every type costs its ID in
// ISK, every day of 2020. A type in fail answers 500.
type fakePrices struct {
	*httptest.Server
	calls atomic.Int32
	fail  atomic.Int32
}

func newFakePrices(t *testing.T) *fakePrices {
	f := &fakePrices{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		var id int
		fmt.Sscanf(r.URL.Path, "/api/prices/%d/", &id)
		if int32(id) == f.fail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		var b strings.Builder
		b.WriteString(`{"typeID":` + strconv.Itoa(id))
		for d := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC); d.Year() == 2020; d = d.AddDate(0, 0, 1) {
			fmt.Fprintf(&b, `,%q:%d`, d.Format("2006-01-02"), id)
		}
		fmt.Fprintf(&b, `,"currentPrice":%d}`, id)
		w.Write([]byte(b.String()))
	}))
	t.Cleanup(f.Close)
	return f
}

var priceSDE = &zkbvalue.SDE{Types: map[int32]zkbvalue.TypeInfo{
	587: {Group: 25, Category: 6}, 2873: {Group: 55, Category: 7}, 3829: {Group: 448, Category: 2}, 34: {Group: 18, Category: 4},
}}

// priced is a killmail of 2020 with a Rifter, two autocannons and a
// container with Tritanium in it.
func priced(t *testing.T, id int64, at, zkbJSON string) store.Killmail {
	t.Helper()
	esi := fmt.Sprintf(`{"attackers":[],"killmail_id":%d,"killmail_time":%q,"victim":{"items":[`+
		`{"flag":27,"item_type_id":2873,"quantity_destroyed":2,"singleton":0},`+
		`{"flag":5,"item_type_id":3829,"quantity_destroyed":1,"singleton":0,"items":[{"flag":5,"item_type_id":34,"quantity_dropped":10,"singleton":0}]}`+
		`],"ship_type_id":587}}`, id, at)
	r, err := killmail.Build([]byte(esi), []byte(zkbJSON))
	if err != nil {
		t.Fatal(err)
	}
	return store.Killmail{ID: id, Day: 20200601, Record: r}
}

const allPrices = `{"34":34,"587":587,"2873":2873,"3829":3829}`

func linePrices(t *testing.T, s *store.Store, id int64) string {
	t.Helper()
	q, ok, err := s.Prices(id)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return ""
	}
	js, err := store.AppendPricesJSON(nil, q)
	if err != nil {
		t.Fatal(err)
	}
	return string(js)
}

// counts reads evekills_killmail_prices_total by source/result.
func counts(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "evekills_killmail_prices_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			l := map[string]string{}
			for _, p := range m.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			out[l["source"]+"/"+l["result"]] = m.GetCounter().GetValue()
		}
	}
	return out
}

// testValuer is a Valuer ready for its steps to be called one by one.
func testValuer(ctx context.Context, s *store.Store, zkb *fakePrices, m *Metrics) *Valuer {
	v := &Valuer{
		Store:   s,
		Prices:  &zkbprices.Client{BaseURL: zkb.URL, HTTP: zkb.Client(), UserAgent: "test"},
		LoadSDE: func(context.Context) (*zkbvalue.SDE, error) { return priceSDE, nil },
		Log:     quiet, Metrics: m, Batch: 1, Idle: time.Hour, Debounce: time.Millisecond,
	}
	v.defaults()
	v.ctx = ctx
	v.pricer = &zkbvalue.Pricer{SDE: priceSDE, History: v.history}
	v.livePricer = &zkbvalue.Pricer{SDE: priceSDE, History: v.history}
	v.walkPricer = &zkbvalue.Pricer{SDE: priceSDE, History: v.history}
	return v
}

// TestValuerPrices: archived killmails get their prices with their
// values, live ones when marked, the ones stored before the prices existed
// from the walk; nobody overwrites prices already there, and no zkb from
// the live feed changes.
func TestValuerPrices(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	zkb := newFakePrices(t)

	// Archived, waiting for values: the value pass prices them.
	s.PutHistory([]store.Killmail{priced(t, 10, "2020-06-01T10:00:00Z", `{"hash":"a"}`), priced(t, 11, "2020-06-01T11:00:00Z", `{"hash":"b"}`)})
	// Live, marked when stored.
	s.PutLive(priced(t, 12, "2020-06-01T12:00:00Z", `{"hash":"c","totalValue":7}`), 1, 1, 2)
	// Archived and valued before the prices existed: the walk prices it.
	s.PutHistory([]store.Killmail{priced(t, 13, "2020-06-01T13:00:00Z", `{"hash":"d"}`)})
	valued := priced(t, 13, "2020-06-01T13:00:00Z", `{"hash":"d","totalValue":6703,"computed":true}`)
	if _, err := s.PutComputed([]store.Computed{{ID: 13, Record: valued.Record}}, nil); err != nil {
		t.Fatal(err)
	}
	// Live, stored before the prices existed (no mark): the walk prices it.
	s.PutLive(priced(t, 14, "2020-06-01T14:00:00Z", `{"hash":"e","totalValue":8}`), 2, 1, 3)
	// Live, with prices already: they stay.
	s.PutLive(priced(t, 15, "2020-06-01T15:00:00Z", `{"hash":"f","totalValue":9}`), 3, 1, 4)
	s.PutPrices([]store.Priced{{ID: 14}, {ID: 15, Prices: map[int32]float64{587: 1}}}, nil)
	// As in production: the value walk is over, 10 and 11 are pending.
	if _, err := s.PutComputed(nil, &store.ValuesState{Done: true, After: 15}); err != nil {
		t.Fatal(err)
	}
	if s.PricesPending() != 1 {
		t.Fatalf("pending %d", s.PricesPending())
	}

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	v := &Valuer{
		Store:   s,
		Prices:  &zkbprices.Client{BaseURL: zkb.URL, HTTP: zkb.Client(), UserAgent: "test"},
		LoadSDE: func(context.Context) (*zkbvalue.SDE, error) { return priceSDE, nil },
		Log:     quiet, Metrics: m, Batch: 1, Idle: time.Hour, Debounce: time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- v.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		vst, _ := s.ValuesState()
		pst, _ := s.PricesState()
		if vst.Done && pst.Done && linePrices(t, s, 11) != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not done: values %+v prices %+v", vst, pst)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Idle for an hour, the loop wakes for a killmail the feed stores.
	s.PutLive(priced(t, 16, "2020-06-01T16:00:00Z", `{"hash":"g","totalValue":10}`), 4, 1, 5)
	for linePrices(t, s, 16) == "" {
		if time.Now().After(deadline) {
			t.Fatal("live killmail not priced")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// 587 + 2*2873 + 3829 + 10*34: the values are summed from the prices.
	if got, _ := getRec(t, s, 10); !strings.Contains(got, `"totalValue":10502`) {
		t.Fatalf("killmail 10: %s", got)
	}
	for _, id := range []int64{10, 11, 12, 13, 14} {
		if p := linePrices(t, s, id); p != allPrices {
			t.Errorf("prices of %d: %s", id, p)
		}
	}
	if p := linePrices(t, s, 15); p != `{"587":1}` {
		t.Errorf("prices of 15 overwritten: %s", p)
	}
	for id, want := range map[int64]string{
		12: `"zkb":{"hash":"c","totalValue":7}}`, 14: `"zkb":{"hash":"e","totalValue":8}}`, 15: `"zkb":{"hash":"f","totalValue":9}}`,
	} {
		if got, src := getRec(t, s, id); src != store.SourceLive || !strings.HasSuffix(got, want) {
			t.Errorf("live killmail %d touched: %s", id, got)
		}
	}
	if got, _ := getRec(t, s, 13); !strings.HasSuffix(got, `"zkb":{"hash":"d","totalValue":6703,"computed":true}}`) {
		t.Errorf("killmail 13 rewritten: %s", got)
	}
	if s.PricesPending() != 0 {
		t.Fatalf("pending %d", s.PricesPending())
	}
	// In the first turn the live pricing takes 12 and the value pass 10;
	// the walk then finds 10, 12 and 15 priced and leaves 11, without
	// values yet, to the value pass.
	c := counts(t, reg)
	want := map[string]float64{"value/written": 2, "value/kept": 0, "live/written": 2, "walk/written": 2, "walk/kept": 3}
	for k, n := range want {
		if c[k] != n {
			t.Errorf("%s: %v, want %v (all: %v)", k, c[k], n, c)
		}
	}
	// Four types, each fetched once.
	if n := zkb.calls.Load(); n != 4 {
		t.Errorf("%d price requests", n)
	}
}

// TestLivePricesMissing: a killmail with a type whose history cannot be
// had gets no prices at all and is tried again later, while the others go
// on; it is priced once the history comes.
func TestLivePricesMissing(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	zkb := newFakePrices(t)
	zkb.fail.Store(3829)
	s.PutLive(priced(t, 20, "2020-06-01T12:00:00Z", `{"hash":"c","totalValue":7}`), 1, 1, 2)
	s.PutLive(only(21, 587), 2, 1, 3)
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	ctx := context.Background()
	v := testValuer(ctx, s, zkb, m)
	v.RetryBase = time.Hour
	n, err := v.priceMarked(ctx)
	if err != nil || n != 1 {
		t.Fatalf("handled %d, err %v", n, err)
	}
	if p := linePrices(t, s, 20); p != "" {
		t.Fatalf("partial prices written: %s", p)
	}
	if p := linePrices(t, s, 21); p != `{"587":587}` {
		t.Fatalf("21 held up behind 20: %q", p)
	}
	marks, _ := s.MarkedForPrices(0, 10)
	if len(marks) != 1 || marks[0].ID != 20 || marks[0].Retry.Attempts != 1 || time.Until(marks[0].Retry.Next) < 59*time.Minute {
		t.Fatalf("marks %+v", marks)
	}
	if c := counts(t, reg); c["live/missing"] != 1 || c["live/written"] != 1 {
		t.Fatalf("counts %v", c)
	}
	// Not due yet: left alone, and the loop knows when to come back.
	zkb.fail.Store(0)
	if n, err := v.priceMarked(ctx); err != nil || n != 0 || !v.nextRetry.Equal(marks[0].Retry.Next) {
		t.Fatalf("before its time: %d %v %v", n, err, v.nextRetry)
	}
	s.PutPrices([]store.Priced{{ID: 20, Retry: store.PriceRetry{Attempts: 1, Next: time.Now().Add(-time.Second)}}}, nil)
	if n, err := v.priceMarked(ctx); err != nil || n != 1 {
		t.Fatalf("again: %d %v", n, err)
	}
	if p := linePrices(t, s, 20); p != allPrices || s.PricesPending() != 0 {
		t.Fatalf("prices %s, pending %d", p, s.PricesPending())
	}
}

// only is a killmail of 2020 with a ship and nothing else.
func only(id int64, ship int32) store.Killmail {
	return store.Killmail{ID: id, Day: 20200601, Record: []byte(fmt.Sprintf(
		`{"killmail_id":%d,"killmail_time":"2020-06-01T13:00:00Z","victim":{"ship_type_id":%d},"zkb":{"totalValue":1}}`, id, ship))}
}

// TestPoisonKillmail: a type that always fails holds up nothing. The value
// pass writes the record and its values without prices, the walk goes on
// past it, the others are priced, and the failing killmails are tried a
// few times and given up.
func TestPoisonKillmail(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	zkb := newFakePrices(t)
	zkb.fail.Store(3829)
	// 1 and 2 were stored before the prices existed; 2 cannot be priced.
	s.PutLive(only(1, 587), 1, 1, 2)
	s.PutLive(only(2, 3829), 2, 1, 3)
	// 3 is marked by the live feed and cannot be priced.
	s.PutPrices([]store.Priced{{ID: 1}, {ID: 2}}, nil)
	s.PutLive(only(3, 3829), 3, 1, 4)
	// 4 is archived and waits for its values. Values count the ship in its
	// frigate bay (flag 179) at 0.01 without its price; its line price is
	// the type's, which cannot be had.
	s.PutHistory([]store.Killmail{{ID: 4, Day: 20200601, Record: []byte(
		`{"killmail_id":4,"killmail_time":"2020-06-01T13:00:00Z","victim":{"items":[{"flag":179,"item_type_id":3829,"quantity_dropped":1,"singleton":0}],"ship_type_id":587},"zkb":{"hash":"x"}}`)}})
	if _, err := s.PutComputed(nil, &store.ValuesState{Done: true, After: 3}); err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	ctx := context.Background()
	v := testValuer(ctx, s, zkb, NewMetrics(reg))
	v.RetryBase, v.PriceAttempts = time.Millisecond, 3
	if _, err := v.step(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := getRec(t, s, 4); !strings.Contains(got, `"totalValue":587.01`) || linePrices(t, s, 4) != "" {
		t.Fatalf("value pass: %s %q", got, linePrices(t, s, 4))
	}
	if st, _ := s.PricesState(); st.After != 4 || linePrices(t, s, 1) != `{"587":587}` {
		t.Fatalf("walk stopped: %+v %q", st, linePrices(t, s, 1))
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.PricesPending() > 0 {
		if time.Now().After(deadline) {
			marks, _ := s.MarkedForPrices(0, 10)
			t.Fatalf("never given up: %+v", marks)
		}
		time.Sleep(5 * time.Millisecond)
		if _, err := v.step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{2, 3, 4} {
		if p := linePrices(t, s, id); p != "" {
			t.Errorf("prices of %d: %s", id, p)
		}
	}
	// 2: the walk's attempt, then two retries. 3: three attempts. 4: the
	// value pass's attempt, then two retries.
	c := counts(t, reg)
	want := map[string]float64{"walk/written": 1, "walk/missing": 1, "value/missing": 1, "value/written": 0,
		"live/missing": 4, "live/failed": 3, "live/written": 0}
	for k, n := range want {
		if c[k] != n {
			t.Errorf("%s: %v, want %v (all: %v)", k, c[k], n, c)
		}
	}
}

// TestPricesWalkResumes: the walk keeps its position, moves past a
// killmail it could not price (left to be tried again), and its done flag
// survives a restart.
func TestPricesWalkResumes(t *testing.T) {
	dir := t.TempDir()
	s := newStore(t, dir)
	zkb := newFakePrices(t)
	for id := int64(1); id <= 5; id++ {
		s.PutLive(priced(t, id, "2020-06-01T12:00:00Z", `{"totalValue":1}`), id, 1, id+1)
	}
	// Stored before the prices existed: no marks.
	s.PutPrices([]store.Priced{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}, {ID: 5}}, nil)
	ctx := context.Background()
	v := testValuer(ctx, s, zkb, NewMetrics(nil))
	v.WalkBatch = 2
	zkb.fail.Store(3829)
	st, _ := s.PricesState()
	if done, err := v.walkPrices(ctx, st); done || err != nil {
		t.Fatalf("first step: %v %v", done, err)
	}
	if st, _ = s.PricesState(); st != (store.PricesState{After: 2}) || s.PricesPending() != 2 {
		t.Fatalf("after one step: %+v, pending %d", st, s.PricesPending())
	}
	zkb.fail.Store(0)
	s.Close()

	s = newStore(t, dir)
	v = testValuer(ctx, s, zkb, NewMetrics(nil))
	v.WalkBatch = 2
	for i := 0; ; i++ {
		st, _ = s.PricesState()
		done, err := v.walkPrices(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if i > 10 {
			t.Fatal("walk does not end")
		}
	}
	if p := linePrices(t, s, 1); p != "" {
		t.Fatalf("1 priced by the walk again: %s", p)
	}
	// 1 and 2 come back as retries.
	s.PutPrices([]store.Priced{
		{ID: 1, Retry: store.PriceRetry{Attempts: 1, Next: time.Now().Add(-time.Second)}},
		{ID: 2, Retry: store.PriceRetry{Attempts: 1, Next: time.Now().Add(-time.Second)}},
	}, nil)
	if n, err := v.priceMarked(ctx); err != nil || n != 2 {
		t.Fatalf("retries: %d %v", n, err)
	}
	s.Close()
	s = newStore(t, dir)
	defer s.Close()
	if st, _ := s.PricesState(); !st.Done || st.After != 5 {
		t.Fatalf("after reopen: %+v", st)
	}
	for id := int64(1); id <= 5; id++ {
		if p := linePrices(t, s, id); p != allPrices {
			t.Errorf("prices of %d: %s", id, p)
		}
	}
	if s.PricesPending() != 0 {
		t.Fatalf("pending %d", s.PricesPending())
	}
}
