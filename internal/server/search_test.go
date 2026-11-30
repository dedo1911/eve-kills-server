package server

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// Systems: 142 and 187. Ships: 587, 621, 24690. Characters 1, 3 and 5 in
// corporation 10, 2 and 4 in corporation 20.
func setupSearch(t *testing.T) (*httptest.Server, *Server, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	party := func(char, corp, ship int64) string {
		return fmt.Sprintf(`{"character_id":%d,"corporation_id":%d,"ship_type_id":%d}`, char, corp, ship)
	}
	fight := func(id int64, at string, system int64, zkb, victim string, attackers ...string) store.Killmail {
		esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":%q,"solar_system_id":%d,"victim":%s}`,
			strings.Join(attackers, ","), id, at, system, victim)
		rec, err := killmail.Build([]byte(esi), []byte(zkb))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := killmail.Inspect(rec)
		return store.Killmail{ID: id, Day: info.Day, Record: rec}
	}
	_, err = st.PutHistory([]store.Killmail{
		fight(100, "2026-11-20T10:00:00Z", 142, `{"totalValue":1000000,"solo":true}`,
			party(2, 20, 587), party(1, 10, 621)),
		fight(101, "2026-11-20T12:30:00Z", 142, `{"totalValue":50000000}`,
			party(3, 10, 621), party(2, 20, 587), party(4, 20, 587)),
		fight(102, "2026-11-20T14:00:00Z", 187, `{"totalValue":2000000}`,
			party(1, 10, 587), party(2, 20, 621)),
		fight(103, "2026-11-21T09:00:00Z", 142, `{"totalValue":300000000}`,
			party(4, 20, 24690), party(1, 10, 621), party(3, 10, 621)),
		fight(104, "2026-11-21T11:00:00Z", 187, `{"totalValue":100000,"npc":true}`,
			party(2, 20, 621), `{"corporation_id":1000125}`),
		fight(105, "2026-11-22T10:00:00Z", 142, `{"totalValue":4000000,"awox":true}`,
			party(5, 10, 587), party(3, 10, 621)),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Options{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: prometheus.NewRegistry(), Version: "test"})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, srv, st
}

func post(t *testing.T, url, body string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestSearch(t *testing.T) {
	ts, _, st := setupSearch(t)
	for _, c := range []struct{ query, want string }{
		{"systems=142", "105 103 101 100"},
		{"systems=142,187", "105 104 103 102 101 100"},
		// An exact window: 12:30 plus or minus an hour.
		{"systems=142&from=2026-11-20T11:30:00Z&to=2026-11-20T13:30:00Z", "101"},
		{"systems=142&from=2026-11-20T10:00:00Z&to=2026-11-20T12:30:00Z", "101 100"},
		{"systems=142&from=20261120&to=20261120", "101 100"},
		{"systems=142&from=20261121", "105 103"},
		{"ships=621&ship_role=victim", "104 101"},
		{"ships=621&ship_role=attacker", "105 103 102 100"},
		{"ships=621", "105 104 103 102 101 100"},
		{"ships=24690,587&ship_role=victim", "105 103 102 100"},
		// Dimensions together: all of them on the killmail.
		{"characters=1&systems=142", "103 100"},
		{"characters=1&side=loss&systems=187", "102"},
		{"characters=1&side=kill&systems=187", ""},
		{"corporations=20&ships=587&ship_role=attacker", "101"},
		{"corporations=10,20&alliances=99", ""},
		{"characters=3&corporations=20", "103 101"},
		// Record filters.
		{"systems=142&min_value=4000000", "105 103 101"},
		{"systems=142&max_value=1000000", "100"},
		{"systems=142&min_value=2000000&max_value=60000000", "105 101"},
		{"systems=142&solo=true", "100"},
		{"systems=142&solo=false", "105 103 101"},
		{"corporations=10&awox=true", "105"},
		{"systems=187&npc=true", "104"},
		// No dimension: the day index, bounded by from.
		{"from=20261121&to=20261121", "104 103"},
		{"from=20261121", "105 104 103"},
		{"from=2026-11-20T12:00:00Z&to=2026-11-21T10:00:00Z&min_value=1000000", "103 102 101"},
	} {
		resp, body := get(t, ts.URL+"/v1/killmails/search?"+c.query, "Accept-Encoding", "gzip")
		if resp.StatusCode != 200 || ids(t, body) != c.want {
			t.Errorf("%s: %d %q, want %q", c.query, resp.StatusCode, ids(t, body), c.want)
			continue
		}
		h := resp.Header
		if h.Get("Content-Type") != "application/x-ndjson" || h.Get("Content-Encoding") != "gzip" ||
			h.Get("Cache-Control") != "public, max-age=60" || h.Get("X-More") != "false" ||
			h.Get("X-Next-Before") != "" || h.Get("X-Complete") != "false" {
			t.Errorf("%s: headers %v", c.query, h)
		}
	}
	if resp, _ := get(t, ts.URL+"/v1/killmails/search?systems=142"); !strings.Contains(resp.Header.Get("Access-Control-Expose-Headers"), "X-More") {
		t.Errorf("X-More not exposed: %q", resp.Header.Get("Access-Control-Expose-Headers"))
	}

	// POST: one set at the top level, or several.
	for _, c := range []struct{ body, want string }{
		{`{"systems":[142],"ships":[587],"ship_role":"victim"}`, "105 100"},
		{`{"characters":[1],"side":"kill","limit":1}`, "103"},
		// A battle report: each system with its own window.
		{`{"filters":[{"systems":[142],"from":"2026-11-20T09:00:00Z","to":"2026-11-20T11:00:00Z"},
			{"systems":[187],"from":"20261121","to":"20261121"}]}`, "104 100"},
		// 103 and 100 match both sets and come once.
		{`{"filters":[{"systems":[142]},{"characters":[1]}]}`, "105 103 102 101 100"},
		// A set's record filter does not hide what another set takes.
		{`{"filters":[{"systems":[142],"min_value":100000000},{"characters":[2],"side":"loss","systems":[142]}]}`, "103 100"},
	} {
		resp, body := post(t, ts.URL+"/v1/killmails/search", c.body)
		if resp.StatusCode != 200 || ids(t, body) != c.want {
			t.Errorf("POST %s: %d %q, want %q", c.body, resp.StatusCode, body, c.want)
		}
	}

	// Complete once the archive is imported and both indexes are built.
	st.SetHistorySynced(time.Now())
	st.IndexBackfill(100)
	if resp, _ := get(t, ts.URL+"/v1/killmails/search?systems=142"); resp.Header.Get("X-Complete") != "false" {
		t.Fatal("complete without the search index")
	}
	st.SearchIndexBackfill(100)
	if resp, _ := get(t, ts.URL+"/v1/killmails/search?systems=142"); resp.Header.Get("X-Complete") != "true" {
		t.Fatal("not complete with both indexes")
	}
}

// pages follows X-Next-Before while X-More is true and returns every
// killmail and the number of pages.
func pages(t *testing.T, base string) (string, int, []string) {
	t.Helper()
	var all, sizes []string
	before, n := "", 0
	for {
		url := base
		if before != "" {
			url += "&before=" + before
		}
		resp, body := get(t, url)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", url, resp.StatusCode, body)
		}
		n++
		got := ids(t, body)
		if got != "" {
			all = append(all, got)
		}
		sizes = append(sizes, fmt.Sprint(len(strings.Fields(got))))
		if resp.Header.Get("X-More") != "true" {
			if resp.Header.Get("X-More") != "false" || resp.Header.Get("X-Next-Before") != "" {
				t.Fatalf("%s: X-More %q X-Next-Before %q", url, resp.Header.Get("X-More"), resp.Header.Get("X-Next-Before"))
			}
			return strings.Join(all, " "), n, sizes
		}
		next := resp.Header.Get("X-Next-Before")
		if next == "" || next == before {
			t.Fatalf("%s: X-Next-Before %q after %q", url, next, before)
		}
		before = next
		if n > 100 {
			t.Fatal("no end")
		}
	}
}

func TestSearchPages(t *testing.T) {
	ts, srv, _ := setupSearch(t)
	// Full pages: the last one is empty.
	got, n, sizes := pages(t, ts.URL+"/v1/killmails/search?systems=142&limit=2")
	if got != "105 103 101 100" || n != 3 || strings.Join(sizes, " ") != "2 2 0" {
		t.Fatalf("limit 2: %q in %d pages %v", got, n, sizes)
	}

	// With a small budget a page stops early, short or empty, and says
	// where; the pages together give the whole answer.
	srv.searchExamine = 3
	for _, c := range []struct{ query, want string }{
		{"systems=142&min_value=100000000", "103"},
		{"characters=1&systems=142", "103 100"},
		{"from=20261120&solo=true", "100"},
		{"systems=142,187&ships=621", "105 104 103 102 101 100"},
	} {
		got, n, sizes := pages(t, ts.URL+"/v1/killmails/search?"+c.query)
		if got != c.want || n < 2 {
			t.Errorf("%s: %q in %d pages %v, want %q", c.query, got, n, sizes, c.want)
		}
	}
	got, n, sizes = pages(t, ts.URL+"/v1/killmails/search?systems=142&min_value=100000000")
	short := false
	for _, s := range sizes[:len(sizes)-1] {
		short = short || s == "0"
	}
	if got != "103" || !short {
		t.Fatalf("no empty page before the end: %v", sizes)
	}
}

func TestSearchErrors(t *testing.T) {
	ts, _, _ := setupSearch(t)
	many := make([]string, MaxSearchIDs+1)
	for i := range many {
		many[i] = fmt.Sprint(i + 1)
	}
	for _, query := range []string{
		"",
		"min_value=1",
		"to=20261121",
		"systems=abc",
		"systems=0",
		"characters=99999999999",
		"systems=142&ship_role=pilot",
		"systems=142&side=both",
		"systems=142&from=2026-11-20",
		"systems=142&from=20261122&to=20261121",
		"systems=142&from=2026-11-20T12:00:00Z&to=2026-11-20T11:00:00Z",
		"systems=142&min_value=abc",
		"systems=142&min_value=5&max_value=4",
		"systems=142&solo=yes",
		"systems=142&limit=0",
		"systems=142&limit=1001",
		"systems=142&before=999",
		"systems=142&before=-1",
		"characters=" + strings.Join(many, ","),
	} {
		resp, body := get(t, ts.URL+"/v1/killmails/search?"+query)
		if resp.StatusCode != 400 || !strings.Contains(body, `"error"`) {
			t.Errorf("%q: %d %s, want 400", query, resp.StatusCode, body)
		}
	}
	sets := make([]string, MaxSearchFilters+1)
	for i := range sets {
		sets[i] = `{"systems":[142]}`
	}
	for _, body := range []string{
		`{`,
		`{"system":[142]}`,
		`{"filters":[]}`,
		`{"systems":[142],"filters":[{"systems":[187]}]}`,
		`{"filters":[{"systems":[142]},{"min_value":5}]}`,
		`{"filters":[{"systems":[142],"limit":5}]}`,
		`{"filters":[` + strings.Join(sets, ",") + `]}`,
		`{"systems":[142],"limit":-1}`,
	} {
		resp, b := post(t, ts.URL+"/v1/killmails/search", body)
		if resp.StatusCode != 400 || !strings.Contains(b, `"error"`) {
			t.Errorf("POST %s: %d %s, want 400", body, resp.StatusCode, b)
		}
	}
}
