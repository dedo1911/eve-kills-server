package wk

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/names"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// TestShapeMatchesWandererKills compares the shape of killmail 140161114
// with what wanderer-kills 1.6.2 sent for it on its SSE stream in
// production (testdata/140161114.wanderer-kills.json), from the record
// zKillboard serves (testdata/140161114.zkill.json, the stored format).
func TestShapeMatchesWandererKills(t *testing.T) {
	rec, err := os.ReadFile("testdata/140161114.zkill.json")
	if err != nil {
		t.Fatal(err)
	}
	wantRaw, err := os.ReadFile("testdata/140161114.wanderer-kills.json")
	if err != nil {
		t.Fatal(err)
	}
	// The names wanderer-kills put on it.
	var want map[string]any
	json.Unmarshal(wantRaw, &want)
	ents := map[int64]names.Entity{}
	types := map[int64]string{}
	collect := func(p map[string]any) {
		if id, ok := p["character_id"].(float64); ok {
			ents[int64(id)] = names.Entity{Name: p["character_name"].(string)}
		}
		if id, ok := p["ship_type_id"].(float64); ok {
			types[int64(id)] = p["ship_name"].(string)
		}
	}
	collect(want["victim"].(map[string]any))
	for _, a := range want["attackers"].([]any) {
		collect(a.(map[string]any))
	}

	r, err := parse(rec)
	if err != nil {
		t.Fatal(err)
	}
	k, err := r.shape(ents, types)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(k.JSON, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", " ")
		w, _ := json.MarshalIndent(want, "", " ")
		t.Fatalf("shape differs from wanderer-kills\ngot  %s\nwant %s", g, w)
	}
	if k.SystemID != 30003069 || len(k.Characters) != 4 {
		t.Fatalf("filter fields: %+v", k)
	}
}

func TestShapeAddsCorporationNames(t *testing.T) {
	rec, _ := os.ReadFile("testdata/140161114.zkill.json")
	r, _ := parse(rec)
	k, _ := r.shape(map[int64]names.Entity{
		98744132: {Name: "x Never Regret x", Ticker: "NEVKI", Category: "corporation"},
		99012464: {Name: "C A M E L O T", Category: "alliance"},
	}, nil)
	var got struct {
		Attackers []map[string]any `json:"attackers"`
	}
	json.Unmarshal(k.JSON, &got)
	a := got.Attackers[0]
	if a["corporation_name"] != "x Never Regret x" || a["corporation_ticker"] != "NEVKI" ||
		a["alliance_name"] != "C A M E L O T" || a["alliance_ticker"] != nil || a["character_name"] != nil {
		t.Fatalf("attacker %v", a)
	}
}

// setup runs a store, a hub and the compat server.
func setup(t *testing.T) (*httptest.Server, *store.Store, *Hub) {
	ts, st, hub, _ := setupStoppable(t)
	return ts, st, hub
}

// setupStoppable also returns the function that stops the hub, as a
// shutdown does.
func setupStoppable(t *testing.T) (*httptest.Server, *store.Store, *Hub, context.CancelFunc) {
	t.Helper()
	st, err := store.Open(t.TempDir(), store.Options{CacheBytes: 8 << 20, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// A killmail of an hour ago in 30000142, already stored: preload material.
	put(t, st, 1001, 30000142, time.Now().Add(-time.Hour), 10)
	shaper := &Shaper{}
	hub := &Hub{Store: st, Shaper: shaper, Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go hub.Run(ctx)
	srv := &Server{Hub: hub, Store: st, Shaper: shaper, Log: quiet, Ping: 200 * time.Millisecond}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	// Wait for the hub's first index of the last day.
	deadline := time.Now().Add(5 * time.Second)
	for len(hub.recent.newest(30000142, 5)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("recent index not built")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return ts, st, hub, cancel
}

var seq int64 = 100

func put(t *testing.T, st *store.Store, id, system int64, at time.Time, seqNo int64) {
	t.Helper()
	esi := fmt.Sprintf(`{"attackers":[{"character_id":95000001,"corporation_id":98000001,"damage_done":10,"final_blow":true,"security_status":0.5,"ship_type_id":587}],`+
		`"killmail_id":%d,"killmail_time":%q,"solar_system_id":%d,"victim":{"character_id":95000002,"corporation_id":98000002,"damage_taken":10,"items":[],"ship_type_id":670}}`,
		id, at.UTC().Format(time.RFC3339), system)
	rec, err := killmail.Build([]byte(esi), []byte(fmt.Sprintf(`{"hash":"h%d","totalValue":10000,"npc":false,"href":"x","attackerCount":1}`, id)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutLive(store.Killmail{ID: id, Day: killmail.DayOf(at), Record: rec}, seqNo, at.Unix(), seqNo+1); err != nil {
		t.Fatal(err)
	}
}

func TestKillmailLookup(t *testing.T) {
	ts, _, _ := setup(t)
	resp, err := http.Get(ts.URL + "/api/v1/killmail/1001")
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Data struct {
			KillmailID int64          `json:"killmail_id"`
			SystemID   int64          `json:"system_id"`
			KillTime   string         `json:"kill_time"`
			ZKB        map[string]any `json:"zkb"`
			Victim     map[string]any `json:"victim"`
		} `json:"data"`
		Timestamp string `json:"timestamp"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != 200 || body.Data.KillmailID != 1001 || body.Data.SystemID != 30000142 ||
		!strings.HasSuffix(body.Data.KillTime, "Z") || body.Data.ZKB["hash"] != "h1001" ||
		body.Data.ZKB["href"] != nil || body.Data.Victim["items"] != nil || body.Timestamp == "" {
		t.Fatalf("%d %+v", resp.StatusCode, body)
	}
	resp, _ = http.Get(ts.URL + "/api/v1/killmail/999")
	if resp.StatusCode != 404 {
		t.Fatalf("unknown killmail: %d", resp.StatusCode)
	}
}

func TestSSE(t *testing.T) {
	ts, st, _ := setup(t)
	resp, err := http.Get(ts.URL + "/api/v1/kills/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("content type %q", ct)
	}
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	next := func() string {
		select {
		case l := <-lines:
			return l
		case <-time.After(5 * time.Second):
			t.Fatal("no line")
		}
		return ""
	}
	if l := next(); l != "retry: 2000" {
		t.Fatalf("first line %q", l)
	}
	next()
	// Idle: a ping comment.
	if l := next(); l != ": ping" {
		t.Fatalf("ping %q", l)
	}
	next()
	put(t, st, 1002, 30002187, time.Now(), 11)
	l := next()
	if !strings.HasPrefix(l, `data: {"attacker_count":1,`) || !strings.Contains(l, `"killmail_id":1002,`) {
		t.Fatalf("event %q", l)
	}
	// The same killmail sent again by zKillboard is not passed on twice.
	put(t, st, 1002, 30002187, time.Now(), 12)
	put(t, st, 1003, 30002187, time.Now(), 13)
	for {
		l = next()
		if strings.HasPrefix(l, "data: ") {
			break
		}
	}
	if !strings.Contains(l, `"killmail_id":1003,`) {
		t.Fatalf("expected 1003 after the duplicate, got %q", l)
	}
}

// ws connects with a protocol version.
func ws(t *testing.T, ts *httptest.Server, vsn string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/socket/websocket?vsn=" + vsn
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func read(t *testing.T, c *websocket.Conn) []any {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var v []any
	if err := c.ReadJSON(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// readReply reads frames until the phx_reply to ref, skipping the
// killmail_update frames a live killmail may slip in between.
func readReply(t *testing.T, c *websocket.Conn, ref string) []any {
	t.Helper()
	for {
		f := read(t, c)
		if f[3] == "phx_reply" && f[1] == ref {
			return f
		}
		if f[3] != "killmail_update" {
			t.Fatalf("unexpected frame %v", f)
		}
	}
}

// readPreload reads frames until a preload killmail_update.
func readPreload(t *testing.T, c *websocket.Conn) []any {
	t.Helper()
	for {
		f := read(t, c)
		if f[3] == "killmail_update" && f[4].(map[string]any)["preload"] == true {
			return f
		}
	}
}

func TestPhoenixV2(t *testing.T) {
	ts, st, hub := setup(t)
	c := ws(t, ts, "2.0.0")
	// Wanderer: join with its systems, join_ref equal to ref.
	c.WriteJSON([]any{"3", "3", "killmails:lobby", "phx_join", map[string]any{"systems": []int{30000142, 30002187}, "client_identifier": "wanderer_app"}})
	reply := read(t, c)
	if reply[0] != "3" || reply[1] != "3" || reply[2] != "killmails:lobby" || reply[3] != "phx_reply" {
		t.Fatalf("join reply %v", reply)
	}
	p := reply[4].(map[string]any)
	resp := p["response"].(map[string]any)
	if p["status"] != "ok" || resp["status"] != "connected" || fmt.Sprint(resp["subscribed_systems"]) != "[3.0000142e+07 3.0002187e+07]" {
		t.Fatalf("join payload %v", p)
	}
	// The preload: 1001 in 30000142, nothing in 30002187.
	pre := read(t, c)
	pp := pre[4].(map[string]any)
	if pre[0] != "3" || pre[1] != nil || pre[3] != "killmail_update" || pp["preload"] != true ||
		pp["system_id"] != 3.0000142e+07 || len(pp["killmails"].([]any)) != 1 {
		t.Fatalf("preload %v", pre)
	}
	// A live killmail in a subscribed system, and one elsewhere.
	put(t, st, 2001, 30005196, time.Now(), 20)
	put(t, st, 2002, 30002187, time.Now(), 21)
	live := read(t, c)
	lp := live[4].(map[string]any)
	km := lp["killmails"].([]any)[0].(map[string]any)
	if lp["preload"] != false || lp["system_id"] != 3.0002187e+07 || km["killmail_id"] != 2002.0 {
		t.Fatalf("live %v", live)
	}
	// subscribe_systems: reply, then a preload of the new system.
	put(t, st, 2003, 30000144, time.Now().Add(-2*time.Hour), 22)
	// Let the hub pass 2003 on before subscribing, or the socket may get it
	// live as well as in the preload, and the frames below come out of
	// order.
	deadline := time.Now().Add(5 * time.Second)
	for len(hub.recent.newest(30000144, 5)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("2003 not indexed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.WriteJSON([]any{"3", "4", "killmails:lobby", "subscribe_systems", map[string]any{"systems": []int{30000144}}})
	r := readReply(t, c, "4")
	if r[4].(map[string]any)["status"] != "ok" {
		t.Fatalf("subscribe reply %v", r)
	}
	pre = readPreload(t, c)
	if pre[4].(map[string]any)["system_id"] != 3.0000144e+07 {
		t.Fatalf("preload of the new system %v", pre)
	}
	// An invalid system fails the request.
	c.WriteJSON([]any{"3", "5", "killmails:lobby", "subscribe_systems", map[string]any{"systems": []any{"x"}}})
	if r := readReply(t, c, "5"); r[4].(map[string]any)["status"] != "error" {
		t.Fatalf("bad system %v", r)
	}
	// Heartbeat.
	c.WriteJSON([]any{nil, "6", "phoenix", "heartbeat", map[string]any{}})
	if r := readReply(t, c, "6"); r[2] != "phoenix" || r[4].(map[string]any)["status"] != "ok" {
		t.Fatalf("heartbeat %v", r)
	}
}

// phoenix_gen_socket_client, Wanderer's library, sends integer refs; they
// come back as integers.
func TestPhoenixIntegerRefs(t *testing.T) {
	ts, _, _ := setup(t)
	c := ws(t, ts, "2.0.0")
	c.WriteJSON([]any{1, 1, "killmails:lobby", "phx_join", map[string]any{"systems": []int{30000142}}})
	r := read(t, c)
	if r[0] != 1.0 || r[1] != 1.0 || r[3] != "phx_reply" || r[4].(map[string]any)["status"] != "ok" {
		t.Fatalf("join reply %v", r)
	}
	pre := read(t, c)
	if pre[0] != 1.0 || pre[1] != nil || pre[3] != "killmail_update" {
		t.Fatalf("preload %v", pre)
	}
	c.WriteJSON([]any{1, 2, "killmails:lobby", "subscribe_systems", map[string]any{"systems": []int{30000144}}})
	if r := read(t, c); r[1] != 2.0 || r[4].(map[string]any)["status"] != "ok" {
		t.Fatalf("subscribe reply %v", r)
	}
}

// On shutdown a joined channel gets phx_close before the socket closes,
// so Wanderer's client reconnects at once.
func TestPhoenixCloseOnShutdown(t *testing.T) {
	ts, _, _, stop := setupStoppable(t)
	c := ws(t, ts, "2.0.0")
	c.WriteJSON([]any{7, 7, "killmails:lobby", "phx_join", map[string]any{"systems": []int{30002187}}})
	if r := read(t, c); r[3] != "phx_reply" || r[1] != 7.0 {
		t.Fatalf("join reply %v", r)
	}
	stop()
	for {
		f := read(t, c)
		if f[3] == "phx_close" {
			if f[0] != 7.0 || f[1] != 7.0 || f[2] != "killmails:lobby" {
				t.Fatalf("phx_close %v", f)
			}
			return
		}
	}
}

func TestPhoenixV1(t *testing.T) {
	ts, st, _ := setup(t)
	c := ws(t, ts, "1.0.0")
	readObj := func() map[string]any {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var m map[string]any
		if err := c.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	// wanderer-notifier: characters only, preload settings it sends.
	c.WriteJSON(map[string]any{"topic": "killmails:lobby", "event": "phx_join", "ref": "join_1",
		"payload": map[string]any{"systems": []int{}, "character_ids": []int{95000001}, "preload": map[string]any{"enabled": true}}})
	m := readObj()
	if m["ref"] != "join_1" || m["event"] != "phx_reply" || m["payload"].(map[string]any)["status"] != "ok" {
		t.Fatalf("join reply %v", m)
	}
	if _, ok := m["join_ref"]; ok {
		t.Fatal("V1 frames have no join_ref")
	}
	// A killmail of the character, anywhere.
	put(t, st, 3001, 30045324, time.Now(), 30)
	m = readObj()
	if m["event"] != "killmail_update" || m["ref"] != nil {
		t.Fatalf("live %v", m)
	}
	// A second join replaces the subscription.
	c.WriteJSON(map[string]any{"topic": "killmails:lobby", "event": "phx_join", "ref": "join_2",
		"payload": map[string]any{"systems": []int{30000142}, "character_ids": []int{}}})
	m = readObj()
	resp := m["payload"].(map[string]any)["response"].(map[string]any)
	if m["ref"] != "join_2" || fmt.Sprint(resp["subscribed_characters"]) != "[]" {
		t.Fatalf("rejoin %v", m)
	}
	readObj() // preload of 30000142
	c.WriteJSON(map[string]any{"topic": "phoenix", "event": "heartbeat", "ref": "hb_1", "payload": map[string]any{}})
	if m := readObj(); m["ref"] != "hb_1" || m["topic"] != "phoenix" {
		t.Fatalf("heartbeat %v", m)
	}
	// Unknown topic.
	c.WriteJSON(map[string]any{"topic": "other", "event": "phx_join", "ref": "x", "payload": map[string]any{}})
	if m := readObj(); m["payload"].(map[string]any)["status"] != "error" {
		t.Fatalf("unknown topic %v", m)
	}
}

func TestHelpPage(t *testing.T) {
	ts, _, _ := setup(t)
	get := func(path string, header map[string]string, host string) (int, string, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		if host != "" {
			req.Host = host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
	}

	// Straight to the port: the URLs are the port's.
	code, ctype, body := get("/", nil, "")
	direct := strings.TrimPrefix(ts.URL, "http://")
	if code != 200 || !strings.HasPrefix(ctype, "text/html") ||
		!strings.Contains(body, "WANDERER_KILLS_BASE_URL=<span class=\"ws\">ws://"+direct+"</span>") {
		t.Fatalf("direct: %d %s\n%s", code, ctype, body)
	}

	// Through the Gateway, which strips /wanderer.
	_, _, body = get("/", map[string]string{
		"X-Forwarded-Proto":     "https",
		"X-Envoy-Original-Path": "/wanderer/",
	}, "kills.example")
	for _, want := range []string{
		`WANDERER_KILLS_BASE_URL=<span class="ws">wss://kills.example/wanderer</span>`,
		`WANDERER_KILLS_URL=<span class="base">https://kills.example/wanderer</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("gateway: no %s in\n%s", want, body)
		}
	}

	// A header can't inject markup.
	_, _, body = get("/", map[string]string{"X-Envoy-Original-Path": "/<script>x</script>"}, "")
	if strings.Contains(body, "<script>x") {
		t.Fatal("header not escaped")
	}

	// Every other unknown path keeps wanderer-kills' 404.
	code, ctype, body = get("/nope", nil, "")
	if code != 404 || !strings.HasPrefix(ctype, "application/json") || !strings.Contains(body, `"NOT_FOUND"`) {
		t.Fatalf("unknown path: %d %s %s", code, ctype, body)
	}
}
