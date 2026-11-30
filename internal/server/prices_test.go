package server

import (
	"strings"
	"testing"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

// priced is a record with its prices added to its zkb.
func priced(rec, prices string) string {
	return strings.TrimSuffix(rec, "}}") + `,"prices":` + prices + `}}`
}

// checkPrices asks url (which has a query string) without prices, with
// prices=false and with prices=true: the first two must be the same bytes,
// and the third the same with each record of swap replaced.
func checkPrices(t *testing.T, url string, swap map[string]string, postBody string) {
	t.Helper()
	ask := func(u string) string {
		if postBody != "" {
			resp, body := post(t, u, postBody)
			if resp.StatusCode != 200 {
				t.Fatalf("%s: %d %s", u, resp.StatusCode, body)
			}
			return body
		}
		resp, body := get(t, u, "Accept-Encoding", "gzip")
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", u, resp.StatusCode, body)
		}
		return body
	}
	plain, off, on := ask(url), ask(url+"&prices=false"), ask(url+"&prices=true")
	if plain != off || strings.Contains(plain, `"prices"`) {
		t.Fatalf("%s: without the flag\n%s\nprices=false\n%s", url, plain, off)
	}
	want := plain
	for rec, withPrices := range swap {
		if !strings.Contains(plain, rec) {
			t.Fatalf("%s: %s not in the answer\n%s", url, rec, plain)
		}
		want = strings.ReplaceAll(want, rec, withPrices)
	}
	if on != want {
		t.Fatalf("%s: prices=true\n got %s\nwant %s", url, on, want)
	}
}

func TestPricesOnNativeRoutes(t *testing.T) {
	ts, st := setup(t)
	if _, err := st.PutPrices([]store.Priced{
		{ID: 103, Prices: map[int32]float64{587: 1.5, 2873: 10}},
		{ID: 100, Prices: map[int32]float64{670: 10000}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	rec100 := `{"killmail_id":100,"killmail_time":"2026-11-23T10:00:00Z","victim":{},"zkb":{"hash":"a"}}`
	p100 := priced(rec100, `{"670":10000}`)
	p103 := priced(rec103, `{"587":1.5,"2873":10}`)
	if p103 != `{"killmail_id":103,"killmail_time":"2026-11-24T05:00:00Z","victim":{},"zkb":{"hash":"d","totalValue":1.5,"prices":{"587":1.5,"2873":10}}}` {
		t.Fatal(p103)
	}
	both := map[string]string{rec100: p100, rec103: p103}

	resp, body := get(t, ts.URL+"/v1/killmails/103?prices=true")
	if resp.StatusCode != 200 || body != p103 {
		t.Fatalf("one killmail: %d %s", resp.StatusCode, body)
	}
	if _, body := get(t, ts.URL+"/v1/killmails/103"); body != rec103 {
		t.Fatalf("without the flag: %s", body)
	}
	// 101 has no prices: nothing added.
	if _, body := get(t, ts.URL+"/v1/killmails/101?prices=true"); strings.Contains(body, "prices") {
		t.Fatalf("no prices stored: %s", body)
	}
	checkPrices(t, ts.URL+"/v1/killmails/103?x=1", map[string]string{rec103: p103}, "")
	checkPrices(t, ts.URL+"/v1/killmails/batch?ids=100,101,103", both, "")
	checkPrices(t, ts.URL+"/v1/killmails/batch?x=1", both, `{"ids":[100,101,103]}`)
	checkPrices(t, ts.URL+"/v1/killmails?after=0", both, "")
	checkPrices(t, ts.URL+"/v1/days/20261123?x=1", map[string]string{rec100: p100}, "")
	checkPrices(t, ts.URL+"/v1/days/20261124?x=1", map[string]string{rec103: p103}, "")
	checkPrices(t, ts.URL+"/v1/feed?after=0", map[string]string{rec103: p103}, "")

	if resp, _ := get(t, ts.URL+"/v1/killmails/103?prices=maybe"); resp.StatusCode != 400 {
		t.Fatalf("bad flag: %d", resp.StatusCode)
	}

	// The borrowed shapes never change.
	if _, body := get(t, ts.URL+"/api/killID/103/?prices=true"); body != "["+rec103+"]" {
		t.Fatalf("zKillboard shape: %s", body)
	}
	if _, body := get(t, ts.URL+"/ephemeral/5000.json?prices=true"); strings.Contains(body, "prices") {
		t.Fatalf("R2Z2 shape: %s", body)
	}
}

func TestPricesOnEntityAndSearch(t *testing.T) {
	ts, _, st := setupSearch(t)
	if _, err := st.PutPrices([]store.Priced{{ID: 101, Prices: map[int32]float64{587: 2}}}, nil); err != nil {
		t.Fatal(err)
	}
	_, rec101 := get(t, ts.URL+"/v1/killmails/101")
	swap := map[string]string{rec101: priced(rec101, `{"587":2}`)}
	checkPrices(t, ts.URL+"/v1/characters/2/killmails?type=all", swap, "")
	checkPrices(t, ts.URL+"/v1/corporations/20/killmails?type=all", swap, "")
	checkPrices(t, ts.URL+"/v1/killmails/search?systems=142", swap, "")
	checkPrices(t, ts.URL+"/v1/killmails/search?x=1", swap, `{"systems":[142]}`)
}

func TestInsertPrices(t *testing.T) {
	for rec, want := range map[string]string{
		`{"killmail_id":1,"zkb":{}}`:           `{"killmail_id":1,"zkb":{"prices":{"1":2}}}`,
		`{"killmail_id":1,"zkb":{"hash":"a"}}`: `{"killmail_id":1,"zkb":{"hash":"a","prices":{"1":2}}}`,
		`{"zkb":{"labels":["a"],"x":{"y":1}}}`: `{"zkb":{"labels":["a"],"x":{"y":1},"prices":{"1":2}}}`,
		`{"killmail_id":1}`:                    `{"killmail_id":1}`,
	} {
		if got := string(insertPrices([]byte(rec), []byte(`{"1":2}`))); got != want {
			t.Errorf("%s: %s", rec, got)
		}
	}
}

// TestPricesCacheControl: an answer to prices=true where a killmail has no
// prices yet is cached for seconds, not minutes; the others keep their
// header.
func TestPricesCacheControl(t *testing.T) {
	ts, st := setup(t)
	st.PutPrices([]store.Priced{{ID: 103, Prices: map[int32]float64{587: 1}}, {ID: 100, Prices: map[int32]float64{587: 1}}}, nil)
	cc := func(url string) string {
		t.Helper()
		resp, body := get(t, url)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", url, resp.StatusCode, body)
		}
		return resp.Header.Get("Cache-Control")
	}
	for url, want := range map[string]string{
		"/v1/killmails/103?prices=true": "public, max-age=300",
		"/v1/killmails/101?prices=true": "public, max-age=10",
		"/v1/killmails/101":             "public, max-age=300",
		"/v1/days/20261123?prices=true": "public, max-age=10", // 101 has none
		"/v1/days/20261123":             "public, max-age=300",
	} {
		if got := cc(ts.URL + url); got != want {
			t.Errorf("%s: %q, want %q", url, got, want)
		}
	}
	st.PutPrices([]store.Priced{{ID: 101, Prices: map[int32]float64{587: 1}}}, nil)
	if got := cc(ts.URL + "/v1/days/20261123?prices=true"); got != "public, max-age=300" {
		t.Errorf("day all priced: %q", got)
	}

	ts, _, st = setupSearch(t)
	if got := cc(ts.URL + "/v1/characters/2/killmails?prices=true"); got != "public, max-age=10" {
		t.Errorf("entity, unpriced: %q", got)
	}
	if got := cc(ts.URL + "/v1/killmails/search?systems=142&prices=true"); got != "public, max-age=10" {
		t.Errorf("search, unpriced: %q", got)
	}
	for id := int64(100); id <= 105; id++ {
		st.PutPrices([]store.Priced{{ID: id, Prices: map[int32]float64{587: 1}}}, nil)
	}
	if got := cc(ts.URL + "/v1/characters/2/killmails?prices=true"); got != "public, max-age=60" {
		t.Errorf("entity, priced: %q", got)
	}
	if got := cc(ts.URL + "/v1/killmails/search?systems=142&prices=true"); got != "public, max-age=60" {
		t.Errorf("search, priced: %q", got)
	}
	if got := cc(ts.URL + "/v1/killmails/search?systems=142"); got != "public, max-age=60" {
		t.Errorf("search, no flag: %q", got)
	}
}
