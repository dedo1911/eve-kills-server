package stats

import (
	"encoding/json"
	"math"
	"time"
)

// Monthly statistics of a character, corporation or alliance, as
// zKillboard's entity page shows them: per UTC calendar month the kills,
// points and ISK destroyed and the losses, points and ISK lost, and the
// ship types of the victims it killed. They are a family of their own
// beside the totals, with their own version and backfill
// (store/monthly.go), so adding them did not count the totals again.
//
//	b <kind:1> <entity:4> <month:4>   one month (yyyymm): kills, points, ISK destroyed (cents),
//	                                   losses, points lost, ISK lost (cents), and how many of
//	                                   those killmails have values computed here
//	f <kind:1> <entity:4> <type:4>    killmails on which it killed a victim of this type
//
// The ship types it lost are the losses of u. Values are zigzag varints,
// summed by the same merger as the totals.

// Key prefixes of the monthly family.
const (
	PrefixMonths = 'b'
	PrefixKilled = 'f'
)

// Month fields.
const (
	MonthKills = iota
	MonthPoints
	MonthISKDestroyed // cents
	MonthLosses
	MonthPointsLost
	MonthISKLost // cents
	MonthComputed
	MonthLen
)

// MonthOf is the month of t in UTC, as yyyymm.
func MonthOf(t time.Time) uint32 {
	y, m, _ := t.UTC().Date()
	return uint32(y*100 + int(m))
}

// MonthKey is the key of an entity's month.
func MonthKey(kind byte, entity int64, month uint32) []byte {
	return entityKey(PrefixMonths, kind, entity, month)
}

// KilledKey is the key of the victims of one type an entity killed.
func KilledKey(kind byte, entity int64, victimType int64) []byte {
	return entityKey(PrefixKilled, kind, entity, uint32(victimType))
}

// IsMonthlyKey reports whether a key belongs to the monthly family.
func IsMonthlyKey(k []byte) bool {
	return len(k) > 0 && (k[0] == PrefixMonths || k[0] == PrefixKilled)
}

// MonthlyContribution calls add with the merge operands of a stored
// killmail, times sign (1 to add it, -1 to take it back). Each character,
// corporation and alliance counts a killmail once, with its full points
// and value, as the totals do; membership is the one on the killmail.
func MonthlyContribution(rec []byte, sign int64, add func(key, value []byte)) error {
	var r struct {
		record
		ZKB struct {
			TotalValue float64 `json:"totalValue"`
			Points     int64   `json:"points"`
			Computed   bool    `json:"computed"`
		} `json:"zkb"`
	}
	if err := json.Unmarshal(rec, &r); err != nil {
		return err
	}
	month := MonthOf(r.Time)
	isk := int64(math.Round(r.ZKB.TotalValue * 100))
	var computed int64
	if r.ZKB.Computed {
		computed = sign
	}
	valid := func(id int64) bool { return id > 0 && id <= math.MaxUint32 }

	seen := map[[2]int64]bool{}
	for _, a := range r.Attackers {
		for kind, id := range [4]int64{0, a.Character, a.Corporation, a.Alliance} {
			k := [2]int64{int64(kind), id}
			if kind == 0 || !valid(id) || seen[k] {
				continue
			}
			seen[k] = true
			add(MonthKey(byte(kind), id, month), Encode([]int64{sign, sign * r.ZKB.Points, sign * isk, 0, 0, 0, computed}))
			if valid(r.Victim.Ship) {
				add(KilledKey(byte(kind), id, r.Victim.Ship), Encode([]int64{sign}))
			}
		}
	}
	for kind, id := range [4]int64{0, r.Victim.Character, r.Victim.Corporation, r.Victim.Alliance} {
		if kind == 0 || !valid(id) {
			continue
		}
		add(MonthKey(byte(kind), id, month), Encode([]int64{0, 0, 0, sign, sign * r.ZKB.Points, sign * isk, computed}))
	}
	return nil
}
