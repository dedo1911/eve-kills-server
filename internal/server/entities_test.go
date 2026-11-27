package server

import (
	"context"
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
	"github.com/dedo1911/eve-kills-server/internal/names"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

func setupFights(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fight := func(id int64, at, victim, attackers string) store.Killmail {
		esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":%q,"victim":%s}`, attackers, id, at, victim)
		rec, err := killmail.Build([]byte(esi), []byte(`{"hash":"h"}`))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := killmail.Inspect(rec)
		return store.Killmail{ID: id, Day: info.Day, Record: rec}
	}
	// Character 1 (corp 10) kills 2 (corp 20) twice, with 3 once, and dies
	// to 2 once.
	st.PutHistory([]store.Killmail{
		fight(500, "2026-11-20T10:00:00Z", `{"character_id":2,"corporation_id":20}`, `{"character_id":1,"corporation_id":10},{"character_id":3,"corporation_id":10}`),
		fight(510, "2026-11-21T10:00:00Z", `{"character_id":1,"corporation_id":10}`, `{"character_id":2,"corporation_id":20}`),
		fight(520, "2026-11-22T10:00:00Z", `{"character_id":2,"corporation_id":20}`, `{"character_id":1,"corporation_id":10}`),
	})
	srv := New(Options{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: prometheus.NewRegistry(), Version: "test"})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, st
}

func ids(t *testing.T, body string) string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if line == "" {
			continue
		}
		var k struct {
			ID int64 `json:"killmail_id"`
		}
		if err := json.Unmarshal([]byte(line), &k); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		out = append(out, fmt.Sprint(k.ID))
	}
	return strings.Join(out, " ")
}

func TestEntityKillmails(t *testing.T) {
	ts, st := setupFights(t)
	for _, c := range []struct{ path, want string }{
		{"/v1/characters/1/killmails", "520 510 500"},
		{"/v1/characters/1/killmails?type=kills", "520 500"},
		{"/v1/characters/1/killmails?type=losses", "510"},
		{"/v1/characters/1/killmails?from=20261121&to=20261121", "510"},
		{"/v1/characters/3/killmails", "500"},
		{"/v1/corporations/20/killmails?type=losses", "520 500"},
		{"/v1/alliances/99/killmails", ""},
	} {
		resp, body := get(t, ts.URL+c.path, "Accept-Encoding", "gzip")
		if resp.StatusCode != 200 || ids(t, body) != c.want || resp.Header.Get("Content-Type") != "application/x-ndjson" {
			t.Errorf("%s: %d %q, want %q", c.path, resp.StatusCode, ids(t, body), c.want)
		}
		if resp.Header.Get("X-Complete") != "false" {
			t.Errorf("%s: X-Complete %q before the backfill", c.path, resp.Header.Get("X-Complete"))
		}
	}

	// Pages.
	resp, body := get(t, ts.URL+"/v1/characters/1/killmails?limit=2")
	if ids(t, body) != "520 510" || resp.Header.Get("X-Next-Before") != "510" {
		t.Fatalf("page 1: %q next %q", ids(t, body), resp.Header.Get("X-Next-Before"))
	}
	resp, body = get(t, ts.URL+"/v1/characters/1/killmails?limit=2&before=510")
	if ids(t, body) != "500" || resp.Header.Get("X-Next-Before") != "" {
		t.Fatalf("page 2: %q next %q", ids(t, body), resp.Header.Get("X-Next-Before"))
	}

	for _, path := range []string{
		"/v1/characters/0/killmails",
		"/v1/characters/abc/killmails",
		"/v1/characters/99999999999/killmails",
		"/v1/characters/1/killmails?type=both",
		"/v1/characters/1/killmails?before=999",
		"/v1/characters/1/killmails?from=20261122&to=20261121",
		"/v1/characters/1/killmails?from=2026-11-22",
	} {
		if resp, _ := get(t, ts.URL+path); resp.StatusCode != 400 {
			t.Errorf("%s: %d, want 400", path, resp.StatusCode)
		}
	}

	// Complete once the archive is imported and indexed.
	if _, _, err := st.IndexBackfill(100); err != nil {
		t.Fatal(err)
	}
	st.SetHistorySynced(time.Now())
	if resp, _ := get(t, ts.URL+"/v1/characters/1/killmails"); resp.Header.Get("X-Complete") != "true" {
		t.Fatalf("X-Complete %q after the backfill", resp.Header.Get("X-Complete"))
	}
}

func TestEntityStats(t *testing.T) {
	ts, _ := setupFights(t)
	resp, body := get(t, ts.URL+"/v1/characters/1/stats")
	if resp.StatusCode != 200 || strings.TrimSpace(body) != `{"id":1,"kills":2,"losses":1,"from":null,"to":null,"complete":false}` {
		t.Fatalf("stats: %d %s", resp.StatusCode, body)
	}
	_, body = get(t, ts.URL+"/v1/corporations/10/stats?from=20261121")
	if strings.TrimSpace(body) != `{"id":10,"kills":1,"losses":1,"from":"20261121","to":null,"complete":false}` {
		t.Fatalf("period: %s", body)
	}

	// Killmail 500 has both 1 and 3: the total counts it once.
	want := `{"ids":{"1":{"kills":2,"losses":1},"3":{"kills":1,"losses":0},"4":{"kills":0,"losses":0}},"total":{"kills":2,"losses":1},"from":null,"to":null,"complete":false}`
	if _, body := get(t, ts.URL+"/v1/characters/stats?ids=1,3,4"); strings.TrimSpace(body) != want {
		t.Fatalf("batch GET: %s", body)
	}
	resp, err := http.Post(ts.URL+"/v1/characters/stats", "application/json", strings.NewReader(`{"ids":[1,3,4],"to":"20261121"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want = `{"ids":{"1":{"kills":1,"losses":1},"3":{"kills":1,"losses":0},"4":{"kills":0,"losses":0}},"total":{"kills":1,"losses":1},"from":null,"to":"20261121","complete":false}`
	if resp.StatusCode != 200 || strings.TrimSpace(string(b)) != want {
		t.Fatalf("batch POST: %d %s", resp.StatusCode, b)
	}

	tooMany := make([]string, MaxStatsIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprint(i + 1)
	}
	for _, path := range []string{"/v1/characters/stats", "/v1/characters/stats?ids=1,-2", "/v1/characters/stats?ids=" + strings.Join(tooMany, ",")} {
		if resp, _ := get(t, ts.URL+path); resp.StatusCode != 400 {
			t.Errorf("%s: %d, want 400", path, resp.StatusCode)
		}
	}
}

func TestHealthz(t *testing.T) {
	ts, _ := setupFights(t)
	resp, body := get(t, ts.URL+"/healthz")
	if resp.StatusCode != 200 || body != "ok\n" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("healthz: %d %q %q", resp.StatusCode, body, resp.Header.Get("Cache-Control"))
	}
}

func TestAlltimeStats(t *testing.T) {
	ts, st := setupFights(t)
	resp, body := get(t, ts.URL+"/v1/characters/1/stats/alltime")
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil || resp.StatusCode != 200 {
		t.Fatalf("alltime: %d %s", resp.StatusCode, body)
	}
	for k, want := range map[string]any{"character_id": 1.0, "period": "alltime", "kills": 2.0, "losses": 1.0,
		"efficiency": 67.0, "final_blows": 0.0, "complete": false} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if _, ok := got["topShips"].([]any); !ok {
		t.Errorf("topShips: %v", got["topShips"])
	}
	if rs, ok := got["recentStats"].(map[string]any); !ok || rs["days"] != 90.0 {
		t.Errorf("recentStats: %v", got["recentStats"])
	}
	_, body = get(t, ts.URL+"/v1/corporations/stats/alltime?ids=10,20")
	var batch struct {
		IDs map[string]map[string]any `json:"ids"`
	}
	json.Unmarshal([]byte(body), &batch)
	if batch.IDs["10"]["kills"] != 2.0 || batch.IDs["20"]["losses"] != 2.0 || batch.IDs["10"]["corporation_id"] != 10.0 {
		t.Fatalf("batch: %s", body)
	}
	if _, lists := batch.IDs["10"]["topShips"]; lists {
		t.Fatal("the batch carries lists")
	}
	_ = st
}

type fakeNamer struct{}

func (fakeNamer) Entities(_ context.Context, ids []int64) map[int64]names.Entity {
	out := map[int64]names.Entity{}
	for _, id := range ids {
		out[id] = names.Entity{Name: fmt.Sprintf("name-%d", id)}
	}
	return out
}

func (fakeNamer) Types(_ context.Context, ids []int64) map[int64]string { return map[int64]string{} }

func TestAlltimeMembers(t *testing.T) {
	_, st := setupFights(t)
	srv := New(Options{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: prometheus.NewRegistry(), Names: fakeNamer{}})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	_, body := get(t, ts.URL+"/v1/corporations/10/stats/alltime")
	var got struct {
		TopMembers []map[string]any `json:"topMembers"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got.TopMembers)
	if string(b) != `[{"character_id":1,"isk_destroyed":0,"isk_lost":0,"kills":2,"losses":1,"name":"name-1"},{"character_id":3,"isk_destroyed":0,"isk_lost":0,"kills":1,"losses":0,"name":"name-3"}]` {
		t.Fatalf("topMembers: %s", b)
	}
	// A character has no members.
	if _, body := get(t, ts.URL+"/v1/characters/1/stats/alltime"); strings.Contains(body, "topMembers") {
		t.Fatalf("character with members: %s", body)
	}
}
