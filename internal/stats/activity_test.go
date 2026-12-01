package stats

import (
	"fmt"
	"testing"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

func TestActivityContribution(t *testing.T) {
	// Characters 2 and 3 of corp 20 (alliance 200) kill character 1 of
	// corp 10 in a Rifter at 14:30 on 30 November; 3 twice, both in a
	// Merlin, 2 in a Rifter too. Corporation 20 also loses nothing here.
	rec := []byte(`{"killmail_id":5,"killmail_time":"2026-11-30T14:30:00Z","solar_system_id":30000142,
		"victim":{"character_id":1,"corporation_id":10,"ship_type_id":587},
		"attackers":[{"character_id":2,"corporation_id":20,"alliance_id":200,"ship_type_id":587},
			{"character_id":3,"corporation_id":20,"alliance_id":200,"ship_type_id":603},
			{"character_id":3,"corporation_id":20,"alliance_id":200,"ship_type_id":603}],
		"zkb":{"totalValue":1234.5}}`)
	from := killmail.Day(20261101)
	got := map[string][]int64{}
	add := func(sign int64) {
		err := ActivityContribution(rec, sign, from, func(k, v []byte) {
			d, err := Decode(v, ActivityLen)
			if err != nil {
				t.Fatal(err)
			}
			got[fmt.Sprintf("%q", k)] = d
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	add(1)
	day := killmail.Day(20261130)
	kills := func(isk int64) []int64 {
		v := make([]int64, ActivityLen)
		v[14], v[ActivityISKDestroyed] = 1, isk
		return v
	}
	loss := func(isk int64) []int64 {
		v := make([]int64, ActivityLen)
		v[ActivityLosses], v[ActivityISKLost] = 1, isk
		return v
	}
	want := map[string][]int64{
		fmt.Sprintf("%q", ActivityKey(day, Character, 2)):     kills(123450),
		fmt.Sprintf("%q", ActivityKey(day, Character, 3)):     kills(123450),
		fmt.Sprintf("%q", ActivityKey(day, Corporation, 20)):  kills(123450),
		fmt.Sprintf("%q", ActivityKey(day, Alliance, 200)):    kills(123450),
		fmt.Sprintf("%q", ActivityKey(day, Character, 1)):     loss(123450),
		fmt.Sprintf("%q", ActivityKey(day, Corporation, 10)):  loss(123450),
		fmt.Sprintf("%q", ActivityKey(day, System, 30000142)): kills(123450),
		fmt.Sprintf("%q", ActivityKey(day, ShipType, 603)):    kills(123450),
	}
	// The Rifter flew on the killmail and died: both sides on one key.
	rifter := kills(123450)
	rifter[ActivityLosses], rifter[ActivityISKLost] = 1, 123450
	want[fmt.Sprintf("%q", ActivityKey(day, ShipType, 587))] = rifter
	if len(got) != len(want) {
		t.Errorf("%d keys, want %d: %v", len(got), len(want), got)
	}
	for k, w := range want {
		if fmt.Sprint(got[k]) != fmt.Sprint(w) {
			t.Errorf("%s: %v, want %v", k, got[k], w)
		}
	}
	// Taking it back is the exact opposite.
	got = map[string][]int64{}
	add(-1)
	for k, v := range got {
		for i, x := range v {
			if x != -want[k][i] {
				t.Errorf("%s[%d]: %d", k, i, x)
			}
		}
	}
	// A day before from adds nothing.
	n := 0
	ActivityContribution(rec, 1, killmail.Day(20261201), func(k, v []byte) { n++ })
	if n != 0 {
		t.Errorf("%d keys for an expired day", n)
	}
}

func TestActivityEncodingTrimsZeros(t *testing.T) {
	var v [ActivityLen]int64
	v[2] = 1
	if got := EncodeActivity(&v); len(got) != 3 {
		t.Errorf("%d bytes", len(got))
	}
	if got := EncodeActivity(&[ActivityLen]int64{}); len(got) != 0 {
		t.Errorf("zero vector: %d bytes", len(got))
	}
	d, _ := Decode(EncodeActivity(&v), ActivityLen)
	if len(d) != ActivityLen || d[2] != 1 {
		t.Errorf("%v", d)
	}
}

func TestActivityFrom(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 5, 0, 0, time.UTC)
	if got := ActivityFrom(now); got != 20260901 {
		t.Errorf("from %v", got)
	}
	if got := ActivityWindowStart(now, 90); got != 20260902 {
		t.Errorf("window %v", got)
	}
}
