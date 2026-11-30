package zkbvalue

import (
	"sort"
	"time"
)

// TypesOf returns the types whose price a killmail's lines show: the
// victim's ship and every item type in victim.items, the items inside
// containers included, each once, sorted. It is capsuleers-killfeed's set
// (TypesOf in its zkbprices package): the top level and three levels of
// nesting below it. Type 0 and negative IDs are left out.
func TypesOf(k *Killmail) []int32 {
	seen := map[int32]bool{}
	var out []int32
	add := func(t int32) {
		if t > 0 && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	add(k.Victim.Ship)
	var walk func(items []Item, depth int)
	walk = func(items []Item, depth int) {
		for _, it := range items {
			add(it.Type)
			if len(it.Items) > 0 && depth < 3 {
				walk(it.Items, depth+1)
			}
		}
	}
	walk(k.Victim.Items, 0)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Prices returns the price of each type of TypesOf for the killmail,
// rounded to the cent, from the same rule and the same history cutoff as
// Values: called after Values on the same Pricer it reads the memo, so the
// prices are the ones the value fields were summed from. They are prices
// of one unit of the type; the exceptions zKillboard applies to a line
// (blueprint copies, ships in a frigate bay and the golden pod implant at
// 0.01) are not in them. A history that cannot be had is an error, and no
// map at all: a partial one is never returned.
func (p *Pricer) Prices(k *Killmail) (map[int32]float64, error) {
	p.setCutoffFor(k.Time)
	km := KMDate(k.Time)
	types := TypesOf(k)
	out := make(map[int32]float64, len(types))
	for _, t := range types {
		v, err := p.ItemPrice(t, km)
		if err != nil {
			return nil, err
		}
		out[t] = Round2(v)
	}
	return out, nil
}

// setCutoffFor sets the history cutoff for a killmail of time t: none with
// FullHistory, else the kill's price day.
func (p *Pricer) setCutoffFor(t time.Time) {
	if p.FullHistory {
		p.SetCutoff(0)
	} else {
		p.SetCutoff(EpochDay(t.Add(-3601 * time.Second)))
	}
}
