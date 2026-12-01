package intel

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

func TestBandOf(t *testing.T) {
	for system, want := range map[int64]Band{
		30000142: BandHighsec, // Jita, 0.95
		30002813: BandLowsec,  // Tama, 0.28
		30004759: BandNullsec, // 1DQ1-A, -0.39
		30000021: BandPochven, // Kuharah
		31000001: BandDrifter,
		31000005: BandWSpace, // Thera
		31000007: BandWSpace,
		32000001: BandAbyssal,
		30100000: BandNone, // Zarzakh: zKillboard gives it no location label
		0:        BandNone,
		29999999: BandNone,
		99999999: BandNone,
	} {
		if got := BandOf(system); got != want {
			t.Errorf("system %d: band %d, want %d", system, got, want)
		}
	}
}

// sums collects a contribution as key -> summed vector.
func sums(t *testing.T, k *Killmail, sign int64) map[string][]int64 {
	t.Helper()
	out := map[string][]int64{}
	Contribution(k, sign, func(key, value []byte) {
		v, err := Decode(value, out[string(key)])
		if err != nil {
			t.Fatal(err)
		}
		out[string(key)] = v
	})
	return out
}

func parse(t *testing.T, s string) *Killmail {
	t.Helper()
	k, err := Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func counters(v []int64) map[string]int64 {
	out := map[string]int64{}
	for i, x := range v {
		if x != 0 {
			out[Names[i]] = x
		}
	}
	return out
}

func TestContribution(t *testing.T) {
	// Jita, 12 attackers: character 2 twice (Monitor, then a Rifter, no
	// damage), character 3 at -6 security in alliance 100 like the victim
	// but another corporation, ten NPCs. The victim, character 1 of corp
	// 10 and alliance 100, lost a Rifter worth 40M with a cyno fitted.
	npcs := ""
	for i := 0; i < 10; i++ {
		npcs += `,{"corporation_id":1000125,"damage_done":10,"ship_type_id":3740}`
	}
	k := parse(t, `{"killmail_id":5,"killmail_time":"2026-11-30T12:00:00Z","solar_system_id":30000142,
		"victim":{"character_id":1,"corporation_id":10,"alliance_id":100,"ship_type_id":587,
			"items":[{"item_type_id":21096,"flag":27},{"item_type_id":28646,"flag":5}]},
		"attackers":[{"character_id":2,"corporation_id":20,"ship_type_id":45534,"damage_done":0,"security_status":1},
			{"character_id":3,"corporation_id":30,"alliance_id":100,"ship_type_id":587,"damage_done":50,"security_status":-6.2},
			{"character_id":2,"corporation_id":20,"ship_type_id":587,"damage_done":0}`+npcs+`],
		"zkb":{"totalValue":40000000}}`)
	day := killmail.Day(20261130)
	got := sums(t, k, 1)

	c2 := counters(got[string(DayKey(2, day))])
	if fmt.Sprint(c2) != "map[highsec:1 kills:1 mid_gang:1 monitor_appearances:1 sum_attacker_count:13 zero_damage_fleet:1]" {
		t.Errorf("character 2: %v", c2)
	}
	c3 := counters(got[string(DayKey(3, day))])
	if fmt.Sprint(c3) != "map[awox_kills:1 gank_appearances:1 highsec:1 kills:1 mid_gang:1 sum_attacker_count:13]" {
		t.Errorf("character 3: %v", c3)
	}
	c1 := counters(got[string(DayKey(1, day))])
	if fmt.Sprint(c1) != "map[cheap_deaths:1 cyno_deaths:1 losses:1]" {
		t.Errorf("victim: %v", c1)
	}
	// Ships: 2 flew two, once each; the victim lost one.
	for key, want := range map[string]string{
		string(ShipKey(2, day, 45534)): "[1]",
		string(ShipKey(2, day, 587)):   "[1]",
		string(ShipKey(3, day, 587)):   "[1]",
		string(ShipKey(1, day, 587)):   "[0 1]",
		// Targets: the victim's alliance.
		string(TargetKey(2, day, Alliance, 100)): "[1]",
		string(TargetKey(3, day, Alliance, 100)): "[1]",
	} {
		if fmt.Sprint(got[key]) != want {
			t.Errorf("key %q: %v, want %s", key, got[key], want)
		}
	}
	// Three day keys, three ship keys of the attackers, the victim's ship,
	// two target keys: the NPCs count only in the attackers' fleet size.
	if len(got) != 9 {
		t.Errorf("%d keys: %v", len(got), got)
	}

	// Taking it back leaves nothing.
	for key, v := range sums(t, k, -1) {
		g, _ := Decode(Encode(v), got[key])
		for _, x := range g {
			if x != 0 {
				t.Fatalf("key %q not back to zero: %v", key, g)
			}
		}
	}

	var uses []string
	Uses(k, func(char, ship int64, lost bool) { uses = append(uses, fmt.Sprint(char, ship, lost)) })
	if fmt.Sprint(uses) != "[2 45534 false 2 587 false 3 587 false 1 587 true]" {
		t.Errorf("uses: %v", uses)
	}
}

func TestContributionCorners(t *testing.T) {
	// Solo in lowsec, a victim without alliance: the target is its
	// corporation; a cyno in the cargo does not count; 60M is not cheap.
	k := parse(t, `{"killmail_id":6,"killmail_time":"2026-11-30T23:59:59Z","solar_system_id":30002813,
		"victim":{"character_id":1,"corporation_id":10,"ship_type_id":587,"items":[{"item_type_id":21096,"flag":5}]},
		"attackers":[{"character_id":2,"corporation_id":20,"alliance_id":200,"ship_type_id":587,"damage_done":10,"security_status":-9}]
		,"zkb":{"totalValue":60000000}}`)
	got := sums(t, k, 1)
	day := killmail.Day(20261130)
	if c := counters(got[string(DayKey(2, day))]); fmt.Sprint(c) != "map[kills:1 lowsec:1 solo:1 sum_attacker_count:1]" {
		t.Errorf("attacker: %v", c)
	}
	if c := counters(got[string(DayKey(1, day))]); fmt.Sprint(c) != "map[losses:1]" {
		t.Errorf("victim: %v", c)
	}
	if v := got[string(TargetKey(2, day, Corporation, 10))]; fmt.Sprint(v) != "[1]" {
		t.Errorf("target: %v", v)
	}

	// A killmail without a time falls long before the days kept.
	k = parse(t, `{"killmail_id":7}`)
	if k.Day() >= From(time.Now()) {
		t.Errorf("day %s", k.Day())
	}
}

func TestEncode(t *testing.T) {
	v := make([]int64, NumCounters)
	v[Losses] = 1
	if b := Encode(v); len(b) != 1 {
		t.Errorf("a loss takes %d bytes", len(b))
	}
	got, err := Decode(Encode([]int64{0, -1, 300}), []int64{5})
	if err != nil || fmt.Sprint(got) != "[5 -1 300]" {
		t.Errorf("decode: %v %v", got, err)
	}
}

func TestLast(t *testing.T) {
	var l Last
	if !l.Note(100, 7, false) || l.Note(100, 6, false) || l.Note(99, 9, false) || !l.Note(100, 8, false) {
		t.Fatal("uses: by time, then by ID")
	}
	if !l.Note(50, 1, true) {
		t.Fatal("first loss")
	}
	back, err := DecodeLast(l.Encode())
	if err != nil || back != (Last{UsedAt: 100, UsedID: 8, LostAt: 50, LostID: 1}) {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	if _, err := DecodeLast([]byte{1}); err == nil {
		t.Fatal("short value")
	}
}

func TestKeys(t *testing.T) {
	day := killmail.Day(20261130)
	for _, k := range [][]byte{DayKey(9, day), ShipKey(9, day, 587), TargetKey(9, day, Alliance, 1)} {
		if d, ok := KeyDay(k); !ok || d != day {
			t.Errorf("key %q: day %s %v", k, d, ok)
		}
		if binary.BigEndian.Uint32(k[1:5]) != 9 {
			t.Errorf("key %q: character", k)
		}
	}
	if _, ok := KeyDay(LastKey(9, 587)); ok {
		t.Error("L keys have no day")
	}
	if got := fmt.Sprintf("%q %q", ShipKey(1, day, 2), LastKey(1, 2)); got != `"l\x00\x00\x00\x01\x015)\n\x00\x00\x00\x02" "L\x00\x00\x00\x01\x00\x00\x00\x02"` {
		t.Errorf("keys: %s", got)
	}
}

func TestWindow(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if got := WindowStart(now, 90).String(); got != "20260902" {
		t.Errorf("90 days: %s", got)
	}
	if got := WindowStart(now, 1).String(); got != "20261130" {
		t.Errorf("1 day: %s", got)
	}
	// The longest window and one more day.
	if got := From(now); got != WindowStart(now, MaxDays+1) {
		t.Errorf("from: %s", got)
	}
}
