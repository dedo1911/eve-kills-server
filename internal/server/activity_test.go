package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

type activityAnswer struct {
	From         string        `json:"from"`
	Complete     bool          `json:"complete"`
	Grid         [][]int64     `json:"grid"`
	Kills        int64         `json:"kills"`
	Losses       int64         `json:"losses"`
	ISKDestroyed float64       `json:"isk_destroyed"`
	ISKLost      float64       `json:"isk_lost"`
	Last24h      int64         `json:"last_24h"`
	Daily        []activityDay `json:"daily"`
}

func TestActivity(t *testing.T) {
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	seq := int64(0)
	kill := func(id int64, at time.Time, system int64, victim, attackers string, value float64) {
		esi := fmt.Sprintf(`{"attackers":[%s],"killmail_id":%d,"killmail_time":%q,"solar_system_id":%d,"victim":%s}`,
			attackers, id, at.UTC().Format(time.RFC3339), system, victim)
		rec, err := killmail.Build([]byte(esi), []byte(fmt.Sprintf(`{"hash":"h%d","totalValue":%v}`, id, value)))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := killmail.Inspect(rec)
		seq++
		st.PutLive(store.Killmail{ID: id, Day: info.Day, Record: rec}, seq, 1, seq+1)
	}
	// The last Monday at least three days ago, at 13:05.
	now := time.Now().UTC()
	monday := time.Date(now.Year(), now.Month(), now.Day()-3, 13, 5, 0, 0, time.UTC)
	for monday.Weekday() != time.Monday {
		monday = monday.AddDate(0, 0, -1)
	}
	tuesday := monday.AddDate(0, 0, 1).Add(-11 * time.Hour) // 02:05
	const jita, perimeter, otherSystem = 30000142, 30000144, 30000150
	one := `{"character_id":2,"corporation_id":20,"ship_type_id":587}`
	// A: 1 loses a Rondinella (603) in Jita to 2; B: 3 loses in Perimeter
	// to 2; C: 1 loses in Perimeter to 2 and a Rifter-mate (588); D: 4
	// kills in the other system of the region; E: 2 kills half an hour ago.
	kill(1, monday, jita, `{"character_id":1,"corporation_id":10,"ship_type_id":603}`, one, 100)
	kill(2, monday.Add(35*time.Minute), perimeter, `{"character_id":3,"corporation_id":30}`, one, 0)
	kill(3, tuesday, perimeter, `{"character_id":1,"corporation_id":10}`, one+`,{"character_id":5,"corporation_id":20,"ship_type_id":588}`, 50)
	kill(4, monday.Add(45*time.Minute), otherSystem, `{"character_id":3,"corporation_id":30}`, `{"character_id":4,"corporation_id":40}`, 0)
	kill(5, now.Add(-30*time.Minute), jita, `{"character_id":3,"corporation_id":30}`, one, 0)

	sde := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"solarSystemID":30000142,"constellationID":20000020,"regionID":10000002}`)
		fmt.Fprintln(w, `{"solarSystemID":30000144,"constellationID":20000020,"regionID":10000002}`)
		fmt.Fprintln(w, `{"solarSystemID":30000150,"constellationID":20000021,"regionID":10000002}`)
		fmt.Fprintln(w, `{"solarSystemID":30000001,"constellationID":20000001,"regionID":10000001}`)
	}))
	t.Cleanup(sde.Close)
	geo, err := zkbvalue.LoadGeography(context.Background(), sde.Client(), sde.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "test",
		Geography: func() *zkbvalue.Geography { return geo }}
	opts.Registry = prometheus.NewRegistry()
	ts := httptest.NewServer(New(opts))
	t.Cleanup(ts.Close)

	get := func(path string) (int, activityAnswer) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var a activityAnswer
		if resp.StatusCode == 200 {
			if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
				t.Fatal(err)
			}
		}
		return resp.StatusCode, a
	}
	cell := func(a activityAnswer, weekday, hour int) int64 { return a.Grid[weekday][hour] }

	// Character 2: three kills on Monday 13h (two) and Tuesday 2h, plus
	// the one half an hour ago.
	code, a := get("/v1/characters/2/activity")
	if code != 200 || len(a.Grid) != 7 || len(a.Grid[0]) != 24 {
		t.Fatalf("%d %v", code, a.Grid)
	}
	if a.Kills != 4 || a.Losses != 0 || cell(a, 0, 13) != 2 || cell(a, 1, 2) != 1 || a.Last24h != 1 {
		t.Fatalf("character 2: %+v", a)
	}
	if want := now.AddDate(0, 0, -90).Format("2006-01-02"); a.From != want {
		t.Fatalf("from %s, want %s", a.From, want)
	}
	// Newest first, the days with data only: today (the kill of half an
	// hour ago, unless it fell before midnight), Tuesday, Monday.
	n := len(a.Daily)
	if n < 3 || a.Daily[n-1].Date != monday.Format("2006-01-02") || a.Daily[n-1].Kills != 2 ||
		a.Daily[n-2].Date != tuesday.Format("2006-01-02") || a.Daily[n-2].Kills != 1 {
		t.Fatalf("daily: %v", a.Daily)
	}
	// Not complete until the backfill is done.
	if a.Complete {
		t.Fatal("complete before the backfill")
	}
	for {
		s, _, err := st.ActivityBackfill(10)
		if err != nil {
			t.Fatal(err)
		}
		if s.Done {
			break
		}
	}
	if _, a = get("/v1/characters/2/activity"); !a.Complete || a.Kills != 4 {
		t.Fatalf("after the backfill: %+v", a)
	}

	// Character 1 only lost, A (100 ISK) and C (50).
	_, a = get("/v1/characters/1/activity?days=90")
	if a.Kills != 0 || a.Losses != 2 || a.ISKLost != 150 || a.ISKDestroyed != 0 {
		t.Fatalf("character 1: %+v", a)
	}
	// A corporation counts once for its two characters on killmail C.
	_, a = get("/v1/corporations/20/activity")
	if a.Kills != 4 {
		t.Fatalf("corporation 20: %+v", a)
	}
	_, a = get("/v1/alliances/777/activity")
	if a.Kills != 0 || len(a.Daily) != 0 || len(a.Grid) != 7 {
		t.Fatalf("empty: %+v", a)
	}

	// A system counts every killmail in it as a kill: Perimeter has B
	// and C, Monday 13h and Tuesday 2h.
	_, a = get("/v1/systems/30000144/activity")
	if a.Kills != 2 || a.Losses != 0 || cell(a, 0, 13) != 1 || cell(a, 1, 2) != 1 || a.ISKDestroyed != 50 {
		t.Fatalf("system: %+v", a)
	}
	// The constellation sums Jita and Perimeter: A, B, C and E; the region
	// Delve-like adds the other system's D.
	_, a = get("/v1/constellations/20000020/activity")
	if a.Kills != 4 || cell(a, 0, 13) != 2 || a.ISKDestroyed != 150 || a.Last24h != 1 {
		t.Fatalf("constellation: %+v", a)
	}
	_, a = get("/v1/regions/10000002/activity")
	if a.Kills != 5 || cell(a, 0, 13) != 3 || cell(a, 1, 2) != 1 {
		t.Fatalf("region: %+v", a)
	}
	_, a = get("/v1/regions/10000001/activity")
	if a.Kills != 0 {
		t.Fatalf("other region: %+v", a)
	}

	// A ship type: a kill when an attacker flew it, a loss when the victim
	// did. 587 flew on all four of 2's killmails, 588 on C, 603 died in A.
	_, a = get("/v1/ships/587/activity")
	if a.Kills != 4 || a.Losses != 0 {
		t.Fatalf("ship 587: %+v", a)
	}
	_, a = get("/v1/ships/588/activity")
	if a.Kills != 1 || cell(a, 1, 2) != 1 {
		t.Fatalf("ship 588: %+v", a)
	}
	_, a = get("/v1/ships/603/activity")
	if a.Kills != 0 || a.Losses != 1 || a.ISKLost != 100 {
		t.Fatalf("ship 603: %+v", a)
	}

	// Days bound the window: Monday is at least three days back.
	_, a = get("/v1/systems/30000144/activity?days=2")
	if a.Kills != 0 || a.From != now.AddDate(0, 0, -2).Format("2006-01-02") {
		t.Fatalf("days=2: %+v", a)
	}
	if _, a = get("/v1/systems/30000144/activity?days=10"); a.Kills != 2 {
		t.Fatalf("days=10: %+v", a)
	}
	for _, bad := range []string{"0", "91", "-1", "x", ""} {
		want := 400
		if bad == "" {
			want = 200
		}
		if code, _ := get("/v1/systems/30000144/activity?days=" + bad); code != want {
			t.Errorf("days=%q: %d", bad, code)
		}
	}
	for _, path := range []string{"/v1/systems/0/activity", "/v1/systems/x/activity", "/v1/regions/01/activity"} {
		if code, _ := get(path); code != 400 {
			t.Errorf("%s: %d", path, code)
		}
	}

	// Without the SDE's map, constellations and regions are a 503; the
	// rest answers.
	opts.Registry = prometheus.NewRegistry()
	opts.Geography = func() *zkbvalue.Geography { return nil }
	ts2 := httptest.NewServer(New(opts))
	t.Cleanup(ts2.Close)
	for path, want := range map[string]int{"/v1/regions/10000002/activity": 503, "/v1/constellations/20000020/activity": 503, "/v1/systems/30000144/activity": 200} {
		resp, err := http.Get(ts2.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
}
