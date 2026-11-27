package zkbvalue

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Item is one entry of victim.items in an ESI killmail.
type Item struct {
	Type      int32  `json:"item_type_id"`
	Flag      int32  `json:"flag"`
	Destroyed int64  `json:"quantity_destroyed"`
	Dropped   int64  `json:"quantity_dropped"`
	Singleton int32  `json:"singleton"`
	Items     []Item `json:"items"`
}

// Killmail is what the value sums and the flags read from an ESI
// killmail or a stored record.
type Killmail struct {
	ID        int64      `json:"killmail_id"`
	Time      time.Time  `json:"killmail_time"`
	System    int32      `json:"solar_system_id"`
	Victim    Victim     `json:"victim"`
	Attackers []Attacker `json:"attackers"`
}

// Victim is the victim of a killmail.
type Victim struct {
	Character   int64  `json:"character_id"`
	Corporation int64  `json:"corporation_id"`
	Alliance    int64  `json:"alliance_id"`
	Faction     int64  `json:"faction_id"`
	Ship        int32  `json:"ship_type_id"`
	DamageTaken int64  `json:"damage_taken"`
	Items       []Item `json:"items"`
}

// Attacker is one attacker of a killmail.
type Attacker struct {
	Character   int64 `json:"character_id"`
	Corporation int64 `json:"corporation_id"`
	Alliance    int64 `json:"alliance_id"`
	Faction     int64 `json:"faction_id"`
	Ship        int32 `json:"ship_type_id"`
	FinalBlow   bool  `json:"final_blow"`
	Damage      int64 `json:"damage_done"`
}

// Values are zKillboard's value fields of a killmail, in ISK.
type Values struct {
	Fitted         float64
	Dropped        float64
	Destroyed      float64
	Total          float64
	TotalDroppable float64
	// HasDroppable is false before killmail 21112472, where zKillboard
	// has no totalDroppableValue at all.
	HasDroppable bool
}

// oldKillID: before it zKillboard skips totalDroppableValue and treats
// blueprints in cargo as copies.
const oldKillID = 21112472

// fittedLocations are the flag locations zKillboard counts in fittedValue.
// getFlagLocation only ever returns 11, 12, 13, 159, 2663 and 3772 of them.
var fittedLocations = map[int32]bool{11: true, 12: true, 13: true, 87: true, 89: true, 93: true,
	158: true, 159: true, 172: true, 2663: true, 3772: true}

// flagLocation is Info::getFlagLocation: the slot group of an inventory
// flag, 0 for anything else (cargo, drone bay, implants, ...).
func flagLocation(flag int32) int32 {
	for _, r := range [...]struct{ loc, lo, hi int32 }{
		{4, 116, 121}, {12, 27, 34}, {13, 19, 26}, {11, 11, 18}, {159, 159, 163},
		{164, 164, 171}, {2663, 92, 98}, {3772, 125, 132}, {179, 179, 179},
	} {
		if flag >= r.lo && flag <= r.hi {
			return r.loc
		}
	}
	return 0
}

// Values computes the value fields the way cron/3.queueProcess.php does.
func (p *Pricer) Values(k *Killmail) (Values, error) {
	km := KMDate(k.Time)
	if p.FullHistory {
		p.SetCutoff(0)
	} else {
		p.SetCutoff(EpochDay(k.Time.Add(-3601 * time.Second)))
	}
	items := k.Victim.Items
	destroyed, err := p.dValue(k.ID, items, km, false)
	if err != nil {
		return Values{}, err
	}
	dropped, err := p.dValue(k.ID, items, km, true)
	if err != nil {
		return Values{}, err
	}
	ship, err := p.ItemPrice(k.Victim.Ship, km)
	if err != nil {
		return Values{}, err
	}
	destroyed += ship
	fitted, err := p.fittedValue(items, km)
	if err != nil {
		return Values{}, err
	}
	fitted += ship
	droppable, err := p.totalDroppable(k.ID, items, km, false)
	if err != nil {
		return Values{}, err
	}
	return Values{
		Fitted:         Round2(fitted),
		Dropped:        Round2(dropped),
		Destroyed:      Round2(destroyed),
		Total:          Round2(destroyed + dropped),
		TotalDroppable: Round2(droppable),
		HasDroppable:   k.ID >= oldKillID,
	}, nil
}

// dValue is getDValue: every top-level item with a destroyed (or dropped)
// quantity counts in full, with everything inside it.
func (p *Pricer) dValue(killID int64, items []Item, km string, dropped bool) (float64, error) {
	var sum float64
	for _, it := range items {
		qty := it.Destroyed
		if dropped {
			qty = it.Dropped
		}
		if qty <= 0 {
			continue
		}
		v, err := p.processItems(killID, []Item{it}, km, false)
		if err != nil {
			return 0, err
		}
		sum += v
	}
	return sum, nil
}

func (p *Pricer) processItems(killID int64, items []Item, km string, cargo bool) (float64, error) {
	var sum float64
	for _, it := range items {
		v, err := p.itemValue(killID, it, km, cargo)
		if err != nil {
			return 0, err
		}
		sum += v
		if len(it.Items) > 0 {
			v, err := p.processItems(killID, it.Items, km, true)
			if err != nil {
				return 0, err
			}
			sum += v
		}
	}
	return sum, nil
}

// itemValue is processItem and getItemValue: price times both quantities,
// with zKillboard's exceptions.
func (p *Pricer) itemValue(killID int64, it Item, km string, cargo bool) (float64, error) {
	if it.Type == 0 {
		return 0, nil
	}
	var price float64
	switch {
	case it.Type == 33329 && it.Flag == 89: // the golden pod implant cannot be destroyed
		price = 0.01
	case it.Flag == 179: // ships in a frigate bay
		price = 0.01
	default:
		v, err := p.ItemPrice(it.Type, km)
		if err != nil {
			return 0, err
		}
		price = v
	}
	singleton := it.Singleton
	if killID < oldKillID && cargo && strings.Contains(p.SDE.Types[it.Type].Name, "Blueprint") {
		singleton = 2
	}
	if singleton == 2 { // a blueprint copy
		price = 0.01
	}
	return price * float64(it.Dropped+it.Destroyed), nil
}

// fittedValue is getFittedValue: modules, rigs, subsystems and fighters
// in their slots, top level only, without the copy and frigate bay rules.
func (p *Pricer) fittedValue(items []Item, km string) (float64, error) {
	var sum float64
	for _, it := range items {
		if it.Type == 0 || !fittedLocations[flagLocation(it.Flag)] {
			continue
		}
		v, err := p.ItemPrice(it.Type, km)
		if err != nil {
			return 0, err
		}
		sum += v * float64(it.Dropped+it.Destroyed)
	}
	return sum, nil
}

// totalDroppable is getTotalDroppableValue: everything but rigs and
// subsystems, containers included.
func (p *Pricer) totalDroppable(killID int64, items []Item, km string, cargo bool) (float64, error) {
	if killID < oldKillID {
		return 0, nil
	}
	var sum float64
	for _, it := range items {
		switch flagLocation(it.Flag) {
		case 2663, 3772, 89:
			continue
		}
		v, err := p.itemValue(killID, it, km, cargo)
		if err != nil {
			return 0, err
		}
		sum += v
		if len(it.Items) > 0 {
			v, err := p.totalDroppable(killID, it.Items, km, true)
			if err != nil {
				return 0, err
			}
			sum += v
		}
	}
	return sum, nil
}

// ZKB is the zkb object of an archived killmail with computed values: the
// archive's hash, the values and the flags in zKillboard's order
// (totalDroppableValue only where zKillboard has it), and "computed": true
// so they can be told from zKillboard's own.
func ZKB(hash string, v Values, f Flags) []byte {
	b := []byte(`{`)
	if hash != "" {
		h, _ := json.Marshal(hash)
		b = append(b, `"hash":`...)
		b = append(b, h...)
		b = append(b, ',')
	}
	for _, fv := range [...]struct {
		name string
		v    float64
	}{{"fittedValue", v.Fitted}, {"droppedValue", v.Dropped}, {"destroyedValue", v.Destroyed},
		{"totalValue", v.Total}, {"totalDroppableValue", v.TotalDroppable}} {
		if fv.name == "totalDroppableValue" && !v.HasDroppable {
			continue
		}
		b = append(b, '"')
		b = append(b, fv.name...)
		b = append(b, `":`...)
		b = strconv.AppendFloat(b, fv.v, 'f', -1, 64)
		b = append(b, ',')
	}
	b = append(b, `"points":`...)
	b = strconv.AppendInt(b, f.Points, 10)
	b = append(b, `,"npc":`...)
	b = strconv.AppendBool(b, f.NPC)
	b = append(b, `,"solo":`...)
	b = strconv.AppendBool(b, f.Solo)
	b = append(b, `,"awox":`...)
	b = strconv.AppendBool(b, f.Awox)
	return append(b, `,"computed":true}`...)
}
