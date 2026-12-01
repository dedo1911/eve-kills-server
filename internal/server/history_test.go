package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

func TestHistory(t *testing.T) {
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	kill := func(id int64, at, victim, attackers, zkb string) store.Killmail {
		esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":%q,"victim":%s}`, attackers, id, at, victim)
		rec, err := killmail.Build([]byte(esi), []byte(zkb))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := killmail.Inspect(rec)
		return store.Killmail{ID: id, Day: info.Day, Record: rec}
	}
	me := `{"character_id":1,"corporation_id":10}`
	// Character 1 kills a Rifter (587) in October and a Thrasher (16242) in
	// November, and loses a Rifter in November and an unknown type.
	st.PutLive(kill(100, "2026-10-05T10:00:00Z", `{"character_id":2,"corporation_id":20,"ship_type_id":587}`, me, `{"hash":"a","totalValue":300,"points":5}`), 1, 1, 2)
	st.PutLive(kill(101, "2026-11-05T10:00:00Z", `{"character_id":2,"corporation_id":20,"ship_type_id":16242}`, me, `{"hash":"b","totalValue":700,"points":9}`), 2, 1, 3)
	st.PutLive(kill(102, "2026-11-06T10:00:00Z", `{"character_id":1,"corporation_id":10,"ship_type_id":587}`, `{"character_id":2,"corporation_id":20}`, `{"hash":"c","totalValue":300,"points":1}`), 3, 1, 4)
	st.PutLive(kill(103, "2026-11-07T10:00:00Z", `{"character_id":1,"corporation_id":10,"ship_type_id":99999999}`, `{"character_id":2,"corporation_id":20}`, `{"hash":"d","totalValue":0,"points":1}`), 4, 1, 5)
	groups := map[int32]int32{587: 25, 16242: 420}
	srv := New(Options{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: prometheus.NewRegistry(), Version: "test",
		TypeGroups: func() map[int32]int32 { return groups }})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/v1/characters/1/stats/history")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Complete bool           `json:"complete"`
		Groups   []historyGroup `json:"groups"`
		Months   []historyMonth `json:"months"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != 200 {
		t.Fatalf("%d %v", resp.StatusCode, err)
	}
	// Groups by kills, then losses: frigates killed 1 and lost 1, a
	// destroyer killed, the unknown type under group 0.
	if fmt.Sprint(out.Groups) != "[{25 1 1} {420 1 0} {0 0 1}]" {
		t.Fatalf("groups: %v", out.Groups)
	}
	// Months newest first; November's efficiency is 700 over 700 + 300.
	if fmt.Sprint(out.Months) != "[{2026 11 1 9 700 2 2 300 70 0} {2026 10 1 5 300 0 0 0 100 0}]" {
		t.Fatalf("months: %v", out.Months)
	}
	// Nothing imported, no value pass: not complete.
	if out.Complete {
		t.Fatal("complete")
	}

	for path, code := range map[string]int{"/v1/corporations/10/stats/history": 200, "/v1/alliances/0/stats/history": 400, "/v1/characters/x/stats/history": 400} {
		r, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != code {
			t.Errorf("%s: %d, want %d", path, r.StatusCode, code)
		}
	}

	// Without the groups every type is group 0.
	groups = nil
	r, _ := http.Get(ts.URL + "/v1/characters/1/stats/history")
	json.NewDecoder(r.Body).Decode(&out)
	r.Body.Close()
	if fmt.Sprint(out.Groups) != "[{0 2 2}]" {
		t.Fatalf("groups without the SDE: %v", out.Groups)
	}
}
