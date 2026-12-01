package server

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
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

func setup(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	put := func(id int64, at string, zkb string) store.Killmail {
		esi := fmt.Sprintf(`{"killmail_id":%d,"killmail_time":%q,"victim":{}}`, id, at)
		rec, err := killmail.Build([]byte(esi), []byte(zkb))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := killmail.Inspect([]byte(esi))
		return store.Killmail{ID: id, Day: info.Day, Record: rec}
	}
	st.PutHistory([]store.Killmail{
		put(100, "2026-11-23T10:00:00Z", `{"hash":"a"}`),
		put(101, "2026-11-23T11:00:00Z", `{"hash":"b"}`),
		put(102, "2026-11-24T00:00:01Z", `{"hash":"c"}`),
	})
	st.PutLive(put(103, "2026-11-24T05:00:00Z", `{"hash":"d","totalValue":1.5}`), 5000, 1795622350, 5001)
	st.SetDayState(20261123, store.DayState{ZkillTotal: 2, Archived: 2, Inserted: 2, ImportedAt: time.Unix(1795622350, 0).UTC()})
	srv := New(Options{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: prometheus.NewRegistry(), Version: "test", MaxBatch: 3})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, st
}

func get(t *testing.T, url string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	// No transparent gunzip: the tests read what the server sent.
	resp, err := (&http.Transport{DisableCompression: true}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var r io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		r = gz
	}
	b, _ := io.ReadAll(r)
	return resp, string(b)
}

const rec103 = `{"killmail_id":103,"killmail_time":"2026-11-24T05:00:00Z","victim":{},"zkb":{"hash":"d","totalValue":1.5}}`

func TestKillmail(t *testing.T) {
	ts, _ := setup(t)
	resp, body := get(t, ts.URL+"/v1/killmails/103")
	if resp.StatusCode != 200 || body != rec103 || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("no CORS header")
	}
	for _, path := range []string{"/v1/killmails/999", "/v1/killmails/0103", "/v1/killmails/abc"} {
		if resp, _ := get(t, ts.URL+path); resp.StatusCode != 404 {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	if _, body := get(t, ts.URL+"/api/killID/103/"); body != "["+rec103+"]" {
		t.Fatalf("zkill compat: %s", body)
	}
	if _, body := get(t, ts.URL+"/api/killID/103"); body != "["+rec103+"]" {
		t.Fatalf("zkill compat without slash: %s", body)
	}
	if resp, body := get(t, ts.URL+"/api/killID/999/"); resp.StatusCode != 200 || body != "[]" {
		t.Fatalf("zkill compat unknown: %d %s", resp.StatusCode, body)
	}
}

func TestBatch(t *testing.T) {
	ts, _ := setup(t)
	_, body := get(t, ts.URL+"/v1/killmails/batch?ids=103,999,100,103")
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil || len(m) != 2 || string(m["103"]) != rec103 {
		t.Fatalf("GET batch: %s %v", body, err)
	}
	if !strings.HasPrefix(body, `{"103":`) {
		t.Fatalf("not in the order asked: %s", body)
	}
	resp, err := http.Post(ts.URL+"/v1/killmails/batch", "application/json", strings.NewReader(`{"ids":[101]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(string(b), `{"101":{"killmail_id":101`) {
		t.Fatalf("POST batch: %s", b)
	}
	if resp, _ := get(t, ts.URL+"/v1/killmails/batch?ids=1,2,3,4"); resp.StatusCode != 400 {
		t.Fatalf("over the limit: %d", resp.StatusCode)
	}
	if resp, _ := get(t, ts.URL+"/v1/killmails/batch?ids=x"); resp.StatusCode != 400 {
		t.Fatalf("bad id: %d", resp.StatusCode)
	}
}

func lines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

func TestPages(t *testing.T) {
	ts, _ := setup(t)
	resp, body := get(t, ts.URL+"/v1/killmails?after=100&limit=2", "Accept-Encoding", "gzip")
	if resp.Header.Get("Content-Encoding") != "gzip" || resp.Header.Get("X-Next-After") != "102" {
		t.Fatalf("headers %v", resp.Header)
	}
	if l := lines(body); len(l) != 2 || !strings.HasPrefix(l[0], `{"killmail_id":101,`) {
		t.Fatalf("page: %q", l)
	}
	resp, body = get(t, ts.URL+"/v1/killmails?after=102&limit=2")
	if resp.Header.Get("X-Next-After") != "" || len(lines(body)) != 1 {
		t.Fatalf("last page: %v %q", resp.Header, body)
	}

	_, body = get(t, ts.URL+"/v1/days/20261124")
	if l := lines(body); len(l) != 2 || l[1] != rec103 {
		t.Fatalf("day: %q", l)
	}
	if resp, _ := get(t, ts.URL+"/v1/days/2026-11-24"); resp.StatusCode != 400 {
		t.Fatalf("bad day: %d", resp.StatusCode)
	}

	_, body = get(t, ts.URL+"/v1/days")
	var days []struct {
		Day       string          `json:"day"`
		Killmails int             `json:"killmails"`
		History   *store.DayState `json:"history"`
	}
	if err := json.Unmarshal([]byte(body), &days); err != nil || len(days) != 2 || days[0].Day != "20261123" ||
		days[0].History == nil || days[0].History.ZkillTotal != 2 || days[1].Killmails != 2 || days[1].History != nil {
		t.Fatalf("days: %s %v", body, err)
	}
}

func TestFeed(t *testing.T) {
	ts, st := setup(t)
	resp, body := get(t, ts.URL+"/v1/feed?after=0")
	want := `{"sequence_id":5000,"uploaded_at":1795622350,"killmail":` + rec103 + `}`
	if l := lines(body); len(l) != 1 || l[0] != want || resp.Header.Get("X-Last-Sequence") != "5000" {
		t.Fatalf("feed: %q %v", l, resp.Header)
	}

	// A long poll answers as soon as the next killmail is stored.
	go func() {
		time.Sleep(100 * time.Millisecond)
		rec, _ := killmail.Build([]byte(`{"killmail_id":104,"killmail_time":"2026-11-25T00:00:00Z"}`), []byte(`{}`))
		st.PutLive(store.Killmail{ID: 104, Day: 20261125, Record: rec}, 5003, 1795622400, 5004)
	}()
	start := time.Now()
	_, body = get(t, ts.URL+"/v1/feed?after=5000&wait=10s")
	if l := lines(body); len(l) != 1 || !strings.HasPrefix(l[0], `{"sequence_id":5003,`) || time.Since(start) > 5*time.Second {
		t.Fatalf("long poll: %q after %v", l, time.Since(start))
	}

	start = time.Now()
	resp, body = get(t, ts.URL+"/v1/feed?after=5003&wait=1")
	if resp.StatusCode != 200 || body != "" || time.Since(start) < 900*time.Millisecond {
		t.Fatalf("empty long poll: %d %q %v", resp.StatusCode, body, time.Since(start))
	}
}

func TestMetaAndIndex(t *testing.T) {
	ts, _ := setup(t)
	_, body := get(t, ts.URL+"/v1/meta")
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil || m["killmails"] != 4.0 || m["first_day"] != "20261123" || m["last_day"] != "20261124" {
		t.Fatalf("meta: %s", body)
	}
	resp, body := get(t, ts.URL+"/")
	if resp.StatusCode != 200 || !strings.Contains(body, "4 stored") || !strings.Contains(body, "GET  /wanderer ") {
		t.Fatalf("index: %d %s", resp.StatusCode, body)
	}
	if resp, _ := get(t, ts.URL+"/nope"); resp.StatusCode != 404 {
		t.Fatalf("unknown path: %d", resp.StatusCode)
	}
}

func TestEphemeral(t *testing.T) {
	ts, _ := setup(t)
	resp, body := get(t, ts.URL+"/ephemeral/sequence.json")
	if resp.StatusCode != 200 || body != `{"sequence":5000}`+"\n" {
		t.Fatalf("sequence.json: %d %q", resp.StatusCode, body)
	}
	resp, body = get(t, ts.URL+"/ephemeral/5000.json")
	want := `{"killmail_id":103,"hash":"d","esi":{"killmail_id":103,"killmail_time":"2026-11-24T05:00:00Z","victim":{}},"zkb":{"hash":"d","totalValue":1.5},"sequence_id":5000,"uploaded_at":1795622350}` + "\n"
	if resp.StatusCode != 200 || body != want {
		t.Fatalf("5000.json: %d %s", resp.StatusCode, body)
	}
	for _, path := range []string{"/ephemeral/5001.json", "/ephemeral/05000.json", "/ephemeral/5000", "/ephemeral/x.json"} {
		if resp, _ := get(t, ts.URL+path); resp.StatusCode != 404 {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
}
