package stats

import (
	"fmt"
	"testing"
	"time"
)

func TestMonthlyContribution(t *testing.T) {
	// Characters 2 and 3 of corp 20 (alliance 200) kill character 1 of
	// corp 10 in a Rifter on 30 November; 3 twice on the killmail. The
	// value was computed here.
	rec := []byte(`{"killmail_id":5,"killmail_time":"2026-11-30T23:59:59Z",
		"victim":{"character_id":1,"corporation_id":10,"ship_type_id":587},
		"attackers":[{"character_id":2,"corporation_id":20,"alliance_id":200},{"character_id":3,"corporation_id":20,"alliance_id":200},
			{"character_id":3,"corporation_id":20,"alliance_id":200},{"corporation_id":1000125}],
		"zkb":{"totalValue":1234.5,"points":7,"computed":true}}`)
	got := map[string][]int64{}
	err := MonthlyContribution(rec, 1, func(k, v []byte) {
		d, err := Decode(v, 0)
		if err != nil {
			t.Fatal(err)
		}
		got[fmt.Sprintf("%q", k)] = d
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		fmt.Sprintf("%q", MonthKey(Character, 2, 202611)):    "[1 7 123450 0 0 0 1]",
		fmt.Sprintf("%q", MonthKey(Character, 3, 202611)):    "[1 7 123450 0 0 0 1]",
		fmt.Sprintf("%q", MonthKey(Corporation, 20, 202611)): "[1 7 123450 0 0 0 1]",
		fmt.Sprintf("%q", MonthKey(Alliance, 200, 202611)):   "[1 7 123450 0 0 0 1]",
		// The NPC corporation is a corporation like any other.
		fmt.Sprintf("%q", MonthKey(Corporation, 1000125, 202611)): "[1 7 123450 0 0 0 1]",
		fmt.Sprintf("%q", MonthKey(Character, 1, 202611)):         "[0 0 0 1 7 123450 1]",
		fmt.Sprintf("%q", MonthKey(Corporation, 10, 202611)):      "[0 0 0 1 7 123450 1]",
		fmt.Sprintf("%q", KilledKey(Character, 2, 587)):           "[1]",
		fmt.Sprintf("%q", KilledKey(Character, 3, 587)):           "[1]",
		fmt.Sprintf("%q", KilledKey(Corporation, 20, 587)):        "[1]",
		fmt.Sprintf("%q", KilledKey(Alliance, 200, 587)):          "[1]",
		fmt.Sprintf("%q", KilledKey(Corporation, 1000125, 587)):   "[1]",
	}
	if len(got) != len(want) {
		t.Errorf("%d keys, want %d: %v", len(got), len(want), got)
	}
	for k, w := range want {
		if fmt.Sprint(got[k]) != w {
			t.Errorf("%s: %v, want %s", k, got[k], w)
		}
	}
	if MonthOf(time.Date(2026, 12, 1, 0, 0, 0, 0, time.FixedZone("x", 3600))) != 202611 {
		t.Error("the month is UTC's")
	}
}
