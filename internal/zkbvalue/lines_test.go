package zkbvalue

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestTypesOf(t *testing.T) {
	k := &Killmail{}
	k.Victim.Ship = 587
	k.Victim.Items = []Item{
		{Type: 2873}, {Type: 2873}, {Type: 0},
		{Type: 3829, Items: []Item{ // top level
			{Type: 34, Items: []Item{ // nested once
				{Type: 35, Items: []Item{ // twice
					{Type: 36, Items: []Item{ // three times: still listed, as killfeed does
						{Type: 37}, // four times: not
					}},
				}},
			}},
		}},
		{Type: 587},
	}
	if got := TypesOf(k); !reflect.DeepEqual(got, []int32{34, 35, 36, 587, 2873, 3829}) {
		t.Fatalf("types %v", got)
	}
	// No items: the hull alone.
	if got := TypesOf(&Killmail{Victim: Victim{Ship: 670}}); !reflect.DeepEqual(got, []int32{670}) {
		t.Fatalf("capsule %v", got)
	}
}

// TestPricesAreTheValuesPrices: the prices of the lines are the ones the
// value fields were summed from, with the same history cutoff.
func TestPricesAreTheValuesPrices(t *testing.T) {
	types := map[int32]TypeInfo{
		587:   {Group: 25, Category: 6, Name: "Rifter"},
		2873:  {Group: 55, Category: 7, Name: "125mm Gatling AutoCannon II"},
		31000: {Group: 773, Category: 66, Name: "Small Core Defense Field Extender I"},
		34:    {Group: 18, Category: 4, Name: "Tritanium"},
		3829:  {Group: 448, Category: 2, Name: "Small Container"},
	}
	s := flat("2026-11-20", 60, 1_000_000)
	s.Prices[len(s.Prices)-1] = 10 // the kill's own day, cheaper
	hist := map[int32]*Series{587: flat("2026-11-20", 40, 300_000), 2873: s, 34: flat("2026-11-20", 40, 4.333), 3829: flat("2026-11-20", 40, 5_000)}
	bps := map[int32]Blueprint{31000: {Quantity: 3, Materials: map[int32]int64{34: 1000}}}
	p := pricer(hist, types, bps)
	k := &Killmail{ID: 140000000, Time: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	k.Victim.Ship = 587
	k.Victim.Items = []Item{
		{Type: 2873, Flag: 27, Destroyed: 2},
		{Type: 31000, Flag: 92, Destroyed: 1},
		{Type: 3829, Flag: 5, Destroyed: 1, Items: []Item{{Type: 34, Flag: 5, Dropped: 500}}},
	}
	v, err := p.Values(k)
	if err != nil {
		t.Fatal(err)
	}
	prices, err := p.Prices(k)
	if err != nil {
		t.Fatal(err)
	}
	// Tritanium averages to 4.33; the rig is a third of 1000 of them, not
	// rounded by the rule and rounded here.
	want := map[int32]float64{587: 300_000, 2873: 1_000_000, 31000: Round2(1000 * 4.33 / 3), 34: 4.33, 3829: 5_000}
	if !reflect.DeepEqual(prices, want) {
		t.Fatalf("prices %v, want %v", prices, want)
	}
	sum := prices[587] + 2*prices[2873] + 1000*4.33/3 + prices[3829] + 500*prices[34]
	if v.Total != Round2(sum) {
		t.Fatalf("total %v, lines %v", v.Total, Round2(sum))
	}
	// With the whole history, as for killmails before
	// VALUES_FULL_HISTORY_BEFORE, the day's own price.
	p.FullHistory = true
	if prices, _ := p.Prices(k); prices[2873] != 10 {
		t.Fatalf("whole history: %v", prices)
	}
	// A history that cannot be had: no map at all.
	p = pricer(hist, types, bps)
	p.History = func(id int32) (*Series, error) {
		if id == 3829 {
			return nil, ErrNoHistory
		}
		return hist[id], nil
	}
	if prices, err := p.Prices(k); !errors.Is(err, ErrNoHistory) || prices != nil {
		t.Fatalf("partial: %v %v", prices, err)
	}
}
