package server

import (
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

type intelAnswer struct {
	Days       int                       `json:"days"`
	From       string                    `json:"from"`
	Complete   bool                      `json:"complete"`
	Characters map[string]intelCharacter `json:"characters"`
	Error      string                    `json:"error"`
}

func TestIntel(t *testing.T) {
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UTC().Truncate(time.Second)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	kill := func(id int64, when, victim, attackers string, value float64) store.Killmail {
		esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":%q,"solar_system_id":30002813,"victim":%s}`, attackers, id, when, victim)
		rec, err := killmail.Build([]byte(esi), []byte(fmt.Sprintf(`{"hash":"h","totalValue":%v}`, value)))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := killmail.Inspect(rec)
		return store.Killmail{ID: id, Day: info.Day, Record: rec}
	}
	// Character 1 (alliance 100) flies six ship types, a Rifter (587)
	// twice; it loses the Rifter once, 40 days ago, and a Thrasher it never
	// flew. Its targets are character 9's corporation 90.
	victim := `{"character_id":9,"corporation_id":90,"ship_type_id":670}`
	me := func(ship int) string {
		return fmt.Sprintf(`{"character_id":1,"corporation_id":10,"alliance_id":100,"ship_type_id":%d,"damage_done":5}`, ship)
	}
	st.PutHistory([]store.Killmail{
		kill(100, at(50*24*time.Hour), victim, me(587), 1e9),
		kill(101, at(40*24*time.Hour), `{"character_id":1,"corporation_id":10,"alliance_id":100,"ship_type_id":587}`, `{"character_id":9,"corporation_id":90}`, 1e9),
		kill(102, at(30*24*time.Hour), `{"character_id":1,"corporation_id":10,"alliance_id":100,"ship_type_id":16242}`, `{"character_id":9,"corporation_id":90}`, 1e6),
		kill(103, at(6*time.Hour), victim, me(11176), 1e9),
		kill(104, at(5*time.Hour), victim, me(17703), 1e9),
		kill(105, at(4*time.Hour), victim, me(608), 1e9),
		kill(106, at(3*time.Hour), victim, me(11186), 1e9),
		kill(107, at(2*time.Hour), victim, me(587), 1e9),
	})
	srv := New(Options{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: prometheus.NewRegistry(), Version: "test"})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	get := func(method, url, body string) (int, intelAnswer) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+url, strings.NewReader(body))
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var a intelAnswer
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, a
	}

	code, a := get("POST", "/v1/characters/intel", `{"ids":[1,1,42]}`)
	if code != 200 || a.Days != 90 || len(a.Characters) != 2 {
		t.Fatalf("POST: %d %+v", code, a)
	}
	c := a.Characters["1"]
	if !c.HasData || c.Counts["kills"] != 6 || c.Counts["losses"] != 2 || c.Counts["cheap_deaths"] != 1 || c.Counts["lowsec"] != 6 || c.Counts["solo"] != 6 {
		t.Fatalf("counts: %v", c.Counts)
	}
	if fmt.Sprint(c.Ships) != "[{587 2 1} {608 1 0} {11176 1 0} {11186 1 0} {17703 1 0} {16242 0 1}]" {
		t.Fatalf("ships: %v", c.Ships)
	}
	if fmt.Sprint(c.Targets) != "[{corporation 90 6}]" {
		t.Fatalf("targets: %v", c.Targets)
	}
	// The five ships used last, newest first; the Rifter with its loss.
	var last []string
	for _, l := range c.LastShips {
		loss := "-"
		if l.LastLossKillmailID != nil {
			loss = fmt.Sprint(*l.LastLossKillmailID, l.LastLossAt.Format(time.RFC3339) == at(40*24*time.Hour))
		}
		last = append(last, fmt.Sprintf("%d %d %d %s", l.ShipTypeID, l.Kills, l.LastUsedKillmailID, loss))
	}
	if fmt.Sprint(last) != "[587 2 107 101 true 11186 1 106 - 608 1 105 - 17703 1 104 - 11176 1 103 -]" {
		t.Fatalf("last ships: %v", last)
	}
	if n := a.Characters["42"]; n.HasData || n.Counts["kills"] != 0 || n.Ships == nil || n.LastShips == nil {
		t.Fatalf("no data: %+v", n)
	}

	// Ten days: the Rifter's loss and its first use are out of the window,
	// and so is the Thrasher.
	code, a = get("GET", "/v1/characters/intel?ids=1&days=10", "")
	c = a.Characters["1"]
	if code != 200 || a.Days != 10 || c.Counts["losses"] != 0 || c.Counts["kills"] != 5 {
		t.Fatalf("10 days: %d %+v", code, c.Counts)
	}
	if l := c.LastShips[0]; l.ShipTypeID != 587 || l.Kills != 1 || l.LastLossKillmailID != nil {
		t.Fatalf("10 days, last ship: %+v", l)
	}
	if a.From != time.Now().UTC().AddDate(0, 0, -10).Format("20060102") {
		t.Fatalf("from %s", a.From)
	}

	for _, bad := range []struct{ method, url, body string }{
		{"GET", "/v1/characters/intel", ""},
		{"GET", "/v1/characters/intel?ids=1&days=91", ""},
		{"GET", "/v1/characters/intel?ids=1&days=0", ""},
		{"GET", "/v1/characters/intel?ids=x", ""},
		{"POST", "/v1/characters/intel", `{"ids":[0]}`},
		{"POST", "/v1/characters/intel", `{"ids":[1],"days":-1}`},
		{"POST", "/v1/characters/intel", `nope`},
		{"POST", "/v1/characters/intel", `{"ids":[` + strings.Repeat("1,", MaxIntelIDs) + `1]}`},
	} {
		if code, a := get(bad.method, bad.url, bad.body); code != 400 || a.Error == "" {
			t.Errorf("%s %s %s: %d %+v", bad.method, bad.url, bad.body, code, a)
		}
	}
	if code, _ := get("POST", "/v1/characters/intel", `{"ids":[`+strings.Repeat("1,", MaxIntelIDs-1)+`1]}`); code != 200 {
		t.Errorf("%d ids: %d", MaxIntelIDs, code)
	}
}
