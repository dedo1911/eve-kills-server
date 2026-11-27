package zkbvalue

import (
	"testing"
	"time"
)

func day(s string) int32 {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return EpochDay(t)
}

// flat returns a series with the same price on n days ending on last.
func flat(last string, n int, price float64) *Series {
	s := &Series{}
	for i := n - 1; i >= 0; i-- {
		s.Days = append(s.Days, day(last)-int32(i))
		s.Prices = append(s.Prices, price)
	}
	return s
}

func pricer(hist map[int32]*Series, types map[int32]TypeInfo, bps map[int32]Blueprint) *Pricer {
	return &Pricer{
		SDE: &SDE{Types: types, Blueprints: bps},
		History: func(id int32) (*Series, error) {
			if s, ok := hist[id]; ok {
				return s, nil
			}
			return &Series{}, nil
		},
	}
}

func TestAverage(t *testing.T) {
	var p34 []float64
	for i := 1; i <= 34; i++ {
		p34 = append(p34, float64(i))
	}
	p34[0], p34[33] = 0.5, 1e9 // the extremes go
	// 34 values: 3..32 survive (two lowest and two highest dropped).
	if got := Average(p34); got != 17.5 {
		t.Errorf("34 prices: %v", got)
	}
	if got := Average([]float64{1, 2, 3, 4, 5, 6, 7, 100, 200}); got != 4 { // the two highest go
		t.Errorf("9 prices: %v", got)
	}
	if got := Average([]float64{1, 2, 100}); got != 34.33 {
		t.Errorf("3 prices: %v", got)
	}
	if got := Average(nil); got != 0.01 {
		t.Errorf("none: %v", got)
	}
}

func TestMarketPrice(t *testing.T) {
	s := flat("2026-11-19", 60, 100)
	// The price of the 19th is lower than the average: it wins.
	s.Prices[len(s.Prices)-1] = 80
	p := pricer(map[int32]*Series{34: s}, nil, nil)
	// 00:30 on the 20th is priced on the 19th: zKillboard goes back an hour.
	if v, _ := p.ItemPrice(34, "2026-11-20T00:30:00"); v != 80 {
		t.Errorf("kill early on the 20th: %v", v)
	}
	// Later on the 20th there is no price for the 20th yet: the average of
	// the 34 days up to the 19th, the 80 being the lowest and dropped.
	if v, _ := p.ItemPrice(34, "2026-11-20T10:00:00"); v != 100 {
		t.Errorf("kill on the 20th: %v", v)
	}

	// A sparse history: zKillboard walks back as many days as it has
	// entries, so a price 3 entries and 10 days old is out of reach and the
	// type is built (no blueprint here: 0.01).
	sparse := &Series{Days: []int32{day("2020-01-01"), day("2020-01-05"), day("2020-01-10")}, Prices: []float64{5, 6, 7}}
	p = pricer(map[int32]*Series{99: sparse}, nil, nil)
	if v, _ := p.ItemPrice(99, "2020-01-12T12:00:00"); v != 7 { // walk covers the 11th..9th
		t.Errorf("sparse, 2 days after: %v", v)
	}
	if v, _ := p.ItemPrice(99, "2020-01-20T12:00:00"); v != 0.01 {
		t.Errorf("sparse, 10 days after: %v", v)
	}
}

func TestSpecialPrices(t *testing.T) {
	types := map[int32]TypeInfo{
		1:    {Group: 1950, Category: 91, Name: "Rifter Firewall SKIN"},
		670:  {Group: 29, Category: 6, Name: "Capsule"},
		3514: {Group: 30, Category: 6, Name: "Revenant"},
		2233: {Group: 1025, Category: 46, Name: "Customs Office Gantry"},
	}
	hist := map[int32]*Series{1: flat("2026-01-01", 40, 1e6), 3962: flat("2026-01-01", 40, 10), 2867: flat("2026-01-01", 40, 1),
		2871: flat("2026-01-01", 40, 2), 2876: flat("2026-01-01", 40, 3), 2872: flat("2026-01-01", 40, 4)}
	p := pricer(hist, types, nil)
	for _, c := range []struct {
		typeID int32
		km     string
		want   float64
	}{
		{1, "2026-01-02T10:00:00", 0.01},               // SKIN
		{670, "2026-01-02T10:00:00", 10_000},           // capsule
		{3514, "2023-11-30T23:00:00", 100_000_000_000}, // Revenant before the cut-off
		{3514, "2023-12-01T10:00:00", 250_000_000_000}, // the cut-off day already counts as after
		{2233, "2026-01-02T10:00:00", 10 + (1+2+3+4)*8},
	} {
		if v, err := p.ItemPrice(c.typeID, c.km); err != nil || v != c.want {
			t.Errorf("%d at %s: %v %v, want %v", c.typeID, c.km, v, err, c.want)
		}
	}
}

func TestBuildPrice(t *testing.T) {
	// A rig (category 66) is priced at its materials at ME 10, each priced
	// the day before the kill date, as Build hands zKillboard a bare date.
	types := map[int32]TypeInfo{31000: {Group: 773, Category: 66, Name: "Small Core Defense Field Extender I"}}
	bps := map[int32]Blueprint{31000: {Quantity: 1, Materials: map[int32]int64{25589: 9, 25590: 1}}} // 10 and 1 before ME
	hist := map[int32]*Series{
		25589: flat("2026-11-19", 40, 1000),
		25590: flat("2026-11-19", 40, 50_000),
		31000: flat("2026-11-20", 40, 9e9), // the rig's own market is ignored
	}
	hist[25589].Prices[len(hist[25589].Prices)-1] = 900 // the 19th
	p := pricer(hist, types, bps)
	v, err := p.ItemPrice(31000, "2026-11-20T15:00:00")
	if want := 9*900.0 + 50_000; err != nil || v != want {
		t.Fatalf("rig: %v %v, want %v", v, err, want)
	}
}

func TestValues(t *testing.T) {
	types := map[int32]TypeInfo{
		587:   {Group: 25, Category: 6, Name: "Rifter"},
		2873:  {Group: 55, Category: 7, Name: "125mm Gatling AutoCannon II"},
		12608: {Group: 83, Category: 8, Name: "Hail S"},
		34:    {Group: 18, Category: 4, Name: "Tritanium"},
		3829:  {Group: 448, Category: 2, Name: "Small Container"},
		691:   {Group: 105, Category: 9, Name: "Rifter Blueprint"},
		31000: {Group: 773, Category: 66, Name: "Small Core Defense Field Extender I"},
		2203:  {Group: 100, Category: 18, Name: "Acolyte I"},
		33329: {Group: 300, Category: 20, Name: "Genolution 'Auroral' AU-79"},
	}
	hist := map[int32]*Series{
		587: flat("2026-11-19", 40, 300_000), 2873: flat("2026-11-19", 40, 1_000_000), 12608: flat("2026-11-19", 40, 100),
		34: flat("2026-11-19", 40, 4), 3829: flat("2026-11-19", 40, 5_000), 691: flat("2026-11-19", 40, 2_000_000),
		2203: flat("2026-11-19", 40, 2_000), 33329: flat("2026-11-19", 40, 1e9),
	}
	bps := map[int32]Blueprint{31000: {Quantity: 1, Materials: map[int32]int64{34: 1000}}}
	p := pricer(hist, types, bps)
	k := &Killmail{ID: 140000000, Time: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	k.Victim.Ship = 587
	k.Victim.Items = []Item{
		{Type: 2873, Flag: 27, Destroyed: 1},           // high slot, destroyed
		{Type: 2873, Flag: 28, Dropped: 1},             // high slot, dropped
		{Type: 12608, Flag: 27, Dropped: 100},          // ammo loaded in it, fitted
		{Type: 31000, Flag: 92, Destroyed: 1},          // rig: fitted, not droppable
		{Type: 2203, Flag: 87, Dropped: 2},             // drone bay: not fitted
		{Type: 691, Flag: 5, Dropped: 1, Singleton: 2}, // a blueprint copy in cargo
		{Type: 33329, Flag: 89, Destroyed: 1},          // the golden pod implant
		{Type: 3829, Flag: 5, Destroyed: 1, Items: []Item{{Type: 34, Flag: 5, Dropped: 500}}},
	}
	v, err := p.Values(k)
	if err != nil {
		t.Fatal(err)
	}
	rig := 1000 * 4.0 // 1000 Tritanium at ME 10: ceil(0.9*1000) is in the recipe already
	want := Values{
		Fitted:    300_000 + 1_000_000 + 1_000_000 + 100*100 + rig,
		Dropped:   1_000_000 + 100*100 + 2*2_000 + 0.01,
		Destroyed: 300_000 + 1_000_000 + rig + 0.01 + 5_000 + 500*4, // the container counts what is inside
	}
	want.Total = want.Dropped + want.Destroyed
	want.TotalDroppable = 1_000_000*2 + 100*100 + 2*2_000 + 0.01 + 0.01 + 5_000 + 500*4
	want.HasDroppable = true
	for _, f := range []*float64{&want.Fitted, &want.Dropped, &want.Destroyed, &want.Total, &want.TotalDroppable} {
		*f = Round2(*f)
	}
	if v != want {
		t.Fatalf("values\n got %+v\nwant %+v", v, want)
	}

	// Before killmail 21112472 there is no droppable value, and any
	// blueprint inside a container counts as a copy.
	k.ID = 1000
	k.Victim.Items = []Item{{Type: 3829, Flag: 5, Destroyed: 1, Items: []Item{{Type: 691, Flag: 5, Dropped: 1}}}}
	v, _ = p.Values(k)
	if v.TotalDroppable != 0 || v.HasDroppable || v.Destroyed != Round2(300_000+5_000+0.01) {
		t.Fatalf("old killmail: %+v", v)
	}
}

func TestZKB(t *testing.T) {
	got := string(ZKB("abc", Values{Fitted: 1.5, Dropped: 0, Destroyed: 12345678901.25, Total: 12345678901.25, TotalDroppable: 3, HasDroppable: true}, Flags{Points: 7, Solo: true}))
	want := `{"hash":"abc","fittedValue":1.5,"droppedValue":0,"destroyedValue":12345678901.25,"totalValue":12345678901.25,"totalDroppableValue":3,"points":7,"npc":false,"solo":true,"awox":false,"computed":true}`
	if got != want {
		t.Fatalf("ZKB\n got %s\nwant %s", got, want)
	}
	if got := string(ZKB("", Values{Total: 2}, Flags{Points: 1, NPC: true})); got != `{"fittedValue":0,"droppedValue":0,"destroyedValue":0,"totalValue":2,"points":1,"npc":true,"solo":false,"awox":false,"computed":true}` {
		t.Fatalf("old killmail, no hash: %s", got)
	}
}

func TestValuesUseTheHistoryBeforeTheKill(t *testing.T) {
	s := flat("2026-11-20", 60, 100)
	s.Prices[len(s.Prices)-1] = 10 // the kill's own day, cheaper
	types := map[int32]TypeInfo{587: {Group: 25, Category: 6}}
	p := pricer(map[int32]*Series{587: s}, types, nil)
	k := &Killmail{ID: 140000000, Time: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	k.Victim.Ship = 587
	if v, _ := p.Values(k); v.Total != 100 {
		t.Fatalf("as at kill time: %+v", v)
	}
	p.FullHistory = true
	if v, _ := p.Values(k); v.Total != 10 {
		t.Fatalf("whole history: %+v", v)
	}
}

func TestFlags(t *testing.T) {
	sde := &SDE{
		Types: map[int32]TypeInfo{
			587:   {Group: 25, Category: 6},    // Rifter, frigate
			670:   {Group: 29, Category: 6},    // Capsule
			35832: {Group: 1657, Category: 65}, // Astrahus
			2873:  {Group: 55, Category: 7},    // a gun with heat damage
			3829:  {Group: 54, Category: 7},    // a mining laser
		},
		Dogma: map[int32]Dogma{587: {RigSize: 1}, 2873: {MetaLevel: 5, Heat: true}},
	}
	player := func(char, corp int64, ship int32, final bool) Attacker {
		return Attacker{Character: char, Corporation: corp, Ship: ship, FinalBlow: final}
	}
	k := &Killmail{ID: 100000000}
	k.Victim = Victim{Character: 90000001, Corporation: 98000001, Ship: 587,
		Items: []Item{{Type: 2873, Flag: 27, Destroyed: 2}}}

	// One player in a Rifter: solo. Points: base 5, danger 2*(1+2)=6 →
	// (5+6)*1 = 11, one player, same size ships: 11.
	k.Attackers = []Attacker{player(90000002, 98000002, 587, true)}
	if f := sde.Flags(k); f != (Flags{Points: 11, Solo: true}) {
		t.Fatalf("solo: %+v", f)
	}
	// Two players: not solo, points divided by 2*max(1, 1)=2.
	k.Attackers = append(k.Attackers, player(90000003, 98000003, 587, false))
	if f := sde.Flags(k); f != (Flags{Points: 5}) {
		t.Fatalf("two attackers: %+v", f)
	}
	// The final blow from the victim's corporation: awox.
	k.Attackers = []Attacker{player(90000002, 98000001, 587, true)}
	if f := sde.Flags(k); !f.Awox || !f.Solo {
		t.Fatalf("awox: %+v", f)
	}
	// A structure on the killmail: 1 point, not solo.
	k.Attackers = []Attacker{player(90000002, 98000002, 35832, true)}
	if f := sde.Flags(k); f.Points != 1 || f.Solo {
		t.Fatalf("structure: %+v", f)
	}
	// Only NPCs: npc, 1 point.
	k.Attackers = []Attacker{{Corporation: 1000125, Ship: 587, FinalBlow: true}}
	if f := sde.Flags(k); f != (Flags{Points: 1, NPC: true}) {
		t.Fatalf("npc: %+v", f)
	}
	// A capsule is never solo.
	k.Victim.Ship = 670
	k.Attackers = []Attacker{player(90000002, 98000002, 587, true)}
	if f := sde.Flags(k); f.Solo {
		t.Fatalf("capsule: %+v", f)
	}
}
