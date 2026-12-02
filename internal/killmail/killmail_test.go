package killmail

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

const esi = `{"attackers":[{"corporation_id":1000293,"damage_done":563,"final_blow":true,"security_status":0,"ship_type_id":47849}],
 "killmail_id":100386926,"killmail_time":"2022-04-23T22:10:19Z","solar_system_id":32000108,
 "victim":{"character_id":1223335012,"corporation_id":1000066,"damage_taken":563,"items":[],"position":{"x":-14959474076010.016,"y":1,"z":2},"ship_type_id":670}}`

func TestBuild(t *testing.T) {
	zkb := `{"locationID":0,"hash":"33490a1adab3490747d021641ba675c56519ab5d","totalValue":178617850.65,"labels":["npc"]}`
	rec, err := Build([]byte(esi), []byte(zkb))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"attackers":[{"corporation_id":1000293,"damage_done":563,"final_blow":true,"security_status":0,"ship_type_id":47849}],` +
		`"killmail_id":100386926,"killmail_time":"2022-04-23T22:10:19Z","solar_system_id":32000108,` +
		`"victim":{"character_id":1223335012,"corporation_id":1000066,"damage_taken":563,"items":[],"position":{"x":-14959474076010.016,"y":1,"z":2},"ship_type_id":670},` +
		`"zkb":{"locationID":0,"hash":"33490a1adab3490747d021641ba675c56519ab5d","totalValue":178617850.65,"labels":["npc"]}}`
	if string(rec) != want {
		t.Fatalf("got\n%s\nwant\n%s", rec, want)
	}
	if !json.Valid(rec) {
		t.Fatal("not valid JSON")
	}
}

func TestBuildKeepsNumbersVerbatim(t *testing.T) {
	rec, err := Build([]byte(`{"a":1.50,"b":12345678901234567890}`), HashZKB("ab"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(rec), `{"a":1.50,"b":12345678901234567890,"zkb":{"hash":"ab"}}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestBuildEmptyObject(t *testing.T) {
	rec, err := Build([]byte(" {} "), HashZKB(""))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(rec); got != `{"zkb":{}}` {
		t.Fatalf("got %s", got)
	}
}

func TestBuildRejects(t *testing.T) {
	for _, c := range []struct{ esi, zkb string }{
		{`[1]`, `{}`},
		{`{"a":`, `{}`},
		{`{}`, `[]`},
		{`{}`, `null`},
		{`"x"`, `{}`},
	} {
		if _, err := Build([]byte(c.esi), []byte(c.zkb)); err == nil {
			t.Errorf("Build(%s, %s): no error", c.esi, c.zkb)
		}
	}
}

func TestInspect(t *testing.T) {
	info, err := Inspect([]byte(esi))
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != 100386926 || info.Day != 20220423 || !info.Time.Equal(time.Date(2022, 4, 23, 22, 10, 19, 0, time.UTC)) {
		t.Fatalf("got %+v", info)
	}
	for _, bad := range []string{`{}`, `{"killmail_id":1}`, `{"killmail_time":"2022-04-23T22:10:19Z"}`, `nope`} {
		if _, err := Inspect([]byte(bad)); err == nil {
			t.Errorf("Inspect(%s): no error", bad)
		}
	}
}

func TestDay(t *testing.T) {
	d, err := ParseDay("20071205")
	if err != nil || d != 20071205 || d.String() != "20071205" {
		t.Fatalf("ParseDay: %v %v", d, err)
	}
	if !d.Time().Equal(time.Date(2007, 12, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Time: %v", d.Time())
	}
	for _, bad := range []string{"2007125", "20071305", "2007-12-05", "abcdefgh"} {
		if _, err := ParseDay(bad); err == nil {
			t.Errorf("ParseDay(%q): no error", bad)
		}
	}
	if got := DayOf(time.Date(2026, 11, 24, 23, 59, 59, 0, time.FixedZone("x", -3600))); got != 20261125 {
		t.Fatalf("DayOf uses UTC: got %v", got)
	}
}

func TestSplit(t *testing.T) {
	zkb := `{"locationID":0,"hash":"33490a1a","labels":["npc"]}`
	rec, err := Build([]byte(esi), []byte(zkb))
	if err != nil {
		t.Fatal(err)
	}
	gotESI, gotZKB, err := Split(rec)
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	json.Compact(&want, []byte(esi))
	if string(gotESI) != want.String() || string(gotZKB) != zkb {
		t.Fatalf("esi %s\nzkb %s", gotESI, gotZKB)
	}
}

func TestZKBOfAndTimeOf(t *testing.T) {
	zkb := `{"locationID":0,"hash":"33490a1adab3490747d021641ba675c56519ab5d","totalValue":178617850.65,"labels":["npc"]}`
	rec, err := Build([]byte(esi), []byte(zkb))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(ZKBOf(rec)); got != zkb {
		t.Fatalf("zkb: %s", got)
	}
	empty, _ := Build([]byte(`{}`), []byte(`{}`))
	if got := string(ZKBOf(empty)); got != `{}` {
		t.Fatalf("empty zkb: %s", got)
	}
	for _, bad := range []string{`{"killmail_id":1}`, `{"zkb":1}`, ``} {
		if z := ZKBOf([]byte(bad)); z != nil {
			t.Fatalf("%s: %s", bad, z)
		}
	}
	want := time.Date(2022, 4, 23, 22, 10, 19, 0, time.UTC)
	if got, err := TimeOf(rec); err != nil || !got.Equal(want) {
		t.Fatalf("time: %v %v", got, err)
	}
	// Spaces around the colon: the slow path.
	if got, err := TimeOf([]byte(`{"killmail_time" : "2022-04-23T22:10:19Z"}`)); err != nil || !got.Equal(want) {
		t.Fatalf("time, slow path: %v %v", got, err)
	}
	if _, err := TimeOf([]byte(`not json`)); err == nil {
		t.Fatal("no error for a broken record")
	}
}
