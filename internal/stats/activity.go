package stats

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// Activity: kills per UTC hour of the day, per day, of a character,
// corporation, alliance, solar system or ship type, kept for ActivityKeepDays
// days (store/activity.go has the state and the backfill). Constellations
// and regions are not stored: the server sums their systems.
//
//	H <day:4> <kind:1> <entity:4>   one day: the kills of each of the 24 hours,
//	                                then losses, ISK destroyed and ISK lost (cents)
//
// The day comes first, like r, so dropping a day is one range. Values are
// zigzag varints, summed by the same merger as the totals; an operand drops
// its trailing zeros.
//
// A character, corporation or alliance counts once per killmail, by the
// rule of the totals: a kill when it is among the attackers, a loss when it
// is the victim. A solar system counts every killmail in it as a kill and
// no loss. A ship type counts a kill when any attacker flew it (once per
// killmail) and a loss when it is the victim's ship. There is no padding
// filter.

// Kinds of the activity keys beyond the entities'.
const (
	System   byte = 4
	ShipType byte = 5
)

// PrefixActivity is the key prefix of the activity family.
const PrefixActivity = 'H'

// ActivityKeepDays is how many UTC days of activity are kept, today
// included: the 91 a window of 90 days can touch, and one more for the
// prune to run after midnight. Pilot Intel keeps the same.
const ActivityKeepDays = 92

// ActivityMaxDays is the longest window served.
const ActivityMaxDays = 90

// Fields of an activity value: the hourly kills 0..23, then these.
const (
	ActivityLosses       = 24
	ActivityISKDestroyed = 25 // cents
	ActivityISKLost      = 26 // cents
	ActivityLen          = 27
)

// ActivityFrom is the first day of activity kept at now.
func ActivityFrom(now time.Time) killmail.Day {
	return killmail.DayOf(now.UTC().AddDate(0, 0, -(ActivityKeepDays - 1)))
}

// ActivityWindowStart is the first day of a window of days: it starts at
// midnight UTC days days ago and runs to now.
func ActivityWindowStart(now time.Time, days int) killmail.Day {
	return killmail.DayOf(now.UTC().AddDate(0, 0, -days))
}

// ActivityKey is the key of an entity's day.
func ActivityKey(day killmail.Day, kind byte, entity int64) []byte {
	k := make([]byte, 10)
	k[0] = PrefixActivity
	binary.BigEndian.PutUint32(k[1:], uint32(day))
	k[5] = kind
	binary.BigEndian.PutUint32(k[6:], uint32(entity))
	return k
}

// ActivityDayStart is the first possible key of a day: the end of the
// range that drops the days before it.
func ActivityDayStart(day killmail.Day) []byte {
	k := make([]byte, 5)
	k[0] = PrefixActivity
	binary.BigEndian.PutUint32(k[1:], uint32(day))
	return k
}

// IsActivityKey reports whether a key belongs to the activity family.
func IsActivityKey(k []byte) bool { return len(k) > 0 && k[0] == PrefixActivity }

// EncodeActivity writes a vector of ActivityLen sums without its trailing
// zeros.
func EncodeActivity(v *[ActivityLen]int64) []byte {
	n := ActivityLen
	for n > 0 && v[n-1] == 0 {
		n--
	}
	return Encode(v[:n])
}

type activityKey struct {
	kind   byte
	entity int64
}

// ActivityContribution calls add with the merge operands of a stored
// killmail, times sign (1 to add it, -1 to take it back). Nothing is added
// for a killmail of a day before from.
func ActivityContribution(rec []byte, sign int64, from killmail.Day, add func(key, value []byte)) error {
	var r record
	if err := json.Unmarshal(rec, &r); err != nil {
		return err
	}
	day := killmail.DayOf(r.Time)
	if day < from {
		return nil
	}
	hour := r.Time.UTC().Hour()
	isk := int64(math.Round(r.ZKB.TotalValue * 100))
	valid := func(id int64) bool { return id > 0 && id <= math.MaxUint32 }

	sums := map[activityKey]*[ActivityLen]int64{}
	of := func(kind byte, id int64) *[ActivityLen]int64 {
		k := activityKey{kind, id}
		if sums[k] == nil {
			sums[k] = new([ActivityLen]int64)
		}
		return sums[k]
	}
	kill := func(kind byte, id int64) {
		v := of(kind, id)
		v[hour] += sign
		v[ActivityISKDestroyed] += sign * isk
	}
	loss := func(kind byte, id int64) {
		v := of(kind, id)
		v[ActivityLosses] += sign
		v[ActivityISKLost] += sign * isk
	}

	seen := map[activityKey]bool{}
	for _, a := range r.Attackers {
		for kind, id := range [4]int64{0, a.Character, a.Corporation, a.Alliance} {
			k := activityKey{byte(kind), id}
			if kind == 0 || !valid(id) || seen[k] {
				continue
			}
			seen[k] = true
			kill(byte(kind), id)
		}
		if k := (activityKey{ShipType, a.Ship}); valid(a.Ship) && !seen[k] {
			seen[k] = true
			kill(ShipType, a.Ship)
		}
	}
	for kind, id := range [4]int64{0, r.Victim.Character, r.Victim.Corporation, r.Victim.Alliance} {
		if kind != 0 && valid(id) {
			loss(byte(kind), id)
		}
	}
	if valid(r.Victim.Ship) {
		loss(ShipType, r.Victim.Ship)
	}
	if valid(r.System) {
		kill(System, r.System)
	}
	for k, v := range sums {
		add(ActivityKey(day, k.kind, k.entity), EncodeActivity(v))
	}
	return nil
}
