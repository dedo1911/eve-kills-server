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
// had gets no prices at all and keeps its mark; the others go on, and it
// is priced once the history comes.
func TestLivePricesMissing(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	zkb := newFakePrices(t)
	zkb.fail.Store(3829)
	s.PutLive(priced(t, 20, "2020-06-01T12:00:00Z", `{"hash":"c","totalValue":7}`), 1, 1, 2)
	only := store.Killmail{ID: 21, Day: 20200601, Record: []byte(`{"killmail_id":21,"killmail_time":"2020-06-01T13:00:00Z","victim":{"ship_type_id":587},"zkb":{"totalValue":1}}`)}
	s.PutLive(only, 2, 1, 3)
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	ctx := context.Background()
	v := testValuer(ctx, s, zkb, m)
	n, err := v.priceMarked(ctx)
	if err == nil || n != 1 {
		t.Fatalf("handled %d, err %v", n, err)
	}
	if p := linePrices(t, s, 20); p != "" {
		t.Fatalf("partial prices written: %s", p)
	}
	if p := linePrices(t, s, 21); p != `{"587":587}` {
		t.Fatalf("21 held up behind 20: %q", p)
	}
	if ids, _ := s.MarkedForPrices(0, 10); len(ids) != 1 || ids[0] != 20 || s.PricesPending() != 1 {
		t.Fatalf("marks %v, pending %d", ids, s.PricesPending())
	}
	if c := counts(t, reg); c["live/missing"] != 1 || c["live/written"] != 1 {
		t.Fatalf("counts %v", c)
	}
	zkb.fail.Store(0)
	if n, err := v.priceMarked(ctx); err != nil || n != 1 {
		t.Fatalf("again: %d %v", n, err)
	}
	if p := linePrices(t, s, 20); p != allPrices || s.PricesPending() != 0 {
		t.Fatalf("prices %s, pending %d", p, s.PricesPending())
	}
}

// TestPricesWalkResumes: the walk keeps its position, never moves past a
// killmail it could not price, and its done flag survives a restart.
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
	// A history that cannot be had stops the walk before that killmail.
	zkb.fail.Store(3829)
	st, _ := s.PricesState()
	if _, err := v.walkPrices(ctx, st); err == nil {
		t.Fatal("no error")
	}
	if st2, _ := s.PricesState(); st2 != st || linePrices(t, s, 1) != "" {
		t.Fatalf("moved past a failure: %+v", st2)
	}
	zkb.fail.Store(0)
	if done, err := v.walkPrices(ctx, st); done || err != nil {
		t.Fatalf("first step: %v %v", done, err)
	}
	if st, _ = s.PricesState(); st != (store.PricesState{After: 2}) {
		t.Fatalf("after one step: %+v", st)
	}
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
}

// TestStepGoesOnPastAFailedLiveKillmail: a live killmail that cannot be
// priced does not hold up the value pass and the walk; its failure comes
// back at the end of the turn.
func TestStepGoesOnPastAFailedLiveKillmail(t *testing.T) {
	s := newStore(t, t.TempDir())
	defer s.Close()
	zkb := newFakePrices(t)
	only := func(id int64, ship int32) store.Killmail {
		return store.Killmail{ID: id, Day: 20200601, Record: []byte(fmt.Sprintf(
			`{"killmail_id":%d,"killmail_time":"2020-06-01T13:00:00Z","victim":{"ship_type_id":%d},"zkb":{"totalValue":1}}`, id, ship))}
	}
	// 1 was stored before the prices existed; 2 is marked and fails.
	s.PutLive(only(1, 587), 1, 1, 2)
	s.PutPrices([]store.Priced{{ID: 1}}, nil)
	s.PutLive(only(2, 3829), 2, 1, 3)
	// 3 is archived and waits for its values.
	s.PutHistory([]store.Killmail{only(3, 587)})
	if _, err := s.PutComputed(nil, &store.ValuesState{Done: true, After: 2}); err != nil {
		t.Fatal(err)
	}
	zkb.fail.Store(3829)
	ctx := context.Background()
	v := testValuer(ctx, s, zkb, NewMetrics(nil))
	if _, err := v.step(ctx); err == nil {
		t.Fatal("no error")
	}
	if got, _ := getRec(t, s, 3); !strings.Contains(got, `"computed":true`) || linePrices(t, s, 3) != `{"587":587}` {
		t.Fatalf("value pass held up: %s %q", got, linePrices(t, s, 3))
	}
	// The walk prices 1 and stops before 2, which it cannot price either.
	if st, _ := s.PricesState(); st.After != 1 || linePrices(t, s, 1) != `{"587":587}` {
		t.Fatalf("walk: %+v %q", st, linePrices(t, s, 1))
	}
	if s.PricesPending() != 1 {
		t.Fatalf("pending %d", s.PricesPending())
	}
}
