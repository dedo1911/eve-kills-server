// Package intel keeps what Pilot Intel reads about a character: per UTC
// day, counters of its kills and losses, the ships it flew and lost, and
// the corporations and alliances it killed; per ship type, its last use and
// last loss. The definitions are those of the daily rollup Capsuleers
// computed in Postgres (capsuleers.node-queue, rollup_sql.go), kept here for
// the last KeepDays days so that a site can sum any window up to MaxDays.
//
// Keys, integers big-endian:
//
//	j <char:4> <day:4>                       the day's counters (Losses ... Awox)
//	l <char:4> <day:4> <ship:4>              ships: flown (as an attacker), lost
//	o <char:4> <day:4> <kind:1> <entity:4>   kills by the victim's alliance, or by
//	                                         its corporation when it has none
//	L <char:4> <ship:4>                      the ship's last use and last loss:
//	                                         <used at:4> <id:8> <lost at:4> <id:8>
//
// Keys start with the character, so one character's window is one range
// per family. j, l and o are sums, written as merge operands that the
// statistics' merger adds up; L is a maximum, written after a read.
package intel

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// Key prefixes.
const (
	PrefixDays    = 'j'
	PrefixShips   = 'l'
	PrefixTargets = 'o'
	PrefixLast    = 'L'
)

// Prefixes lists the key families, for the version reset and the expiry.
var Prefixes = []byte{PrefixDays, PrefixShips, PrefixTargets, PrefixLast}

// KeepDays is how many UTC days are kept, today included: a window of
// MaxDays starts MaxDays days before today, and one more day covers the
// expiry running a little after midnight.
const KeepDays = 92

// MaxDays is the longest window served.
const MaxDays = 90

// Counters of a day, in the order of the j values. The losses come first
// and the rare counters last: an operand drops its trailing zeros, so a
// loss writes three bytes at most.
const (
	Losses          = iota
	CheapDeaths     // losses of killmails worth less than 50 million ISK
	CynoDeaths      // losses with a cynosural field generator fitted
	Kills           // killmails the character is on as an attacker
	Solo            // ... with one attacker
	SmallGang       // 2 to 5
	MidGang         // 6 to 15
	Fleet           // 16 to 50
	Blob            // more than 50
	SumAttackers    // the attackers of those killmails, summed: the average fleet size
	Highsec         // kills by zKillboard's location label
	Lowsec          //
	Nullsec         //
	WSpace          //
	Monitor         // kills flying a Monitor (fleet commander)
	ZeroDamageFleet // kills with no damage dealt, ten attackers or more
	Gank            // highsec kills by a character under -5 security status
	Awox            // kills of a victim of the same alliance and another corporation
	NumCounters
)

// Names are the counters' names in the API.
var Names = [NumCounters]string{
	"losses", "cheap_deaths", "cyno_deaths", "kills", "solo", "small_gang", "mid_gang", "fleet",
	"blob", "sum_attacker_count", "highsec", "lowsec", "nullsec", "wspace", "monitor_appearances",
	"zero_damage_fleet", "gank_appearances", "awox_kills",
}

// Kinds of target, the same numbers as the statistics.
const (
	Corporation byte = 2
	Alliance    byte = 3
)

const (
	monitorType = 45534
	cheapISK    = 50_000_000
	// A fitted module sits in a low, medium or high slot.
	fittedFlagMin = 11
	fittedFlagMax = 34
)

// cynoTypes are the cynosural field generators: standard, covert and
// industrial.
var cynoTypes = map[int64]bool{21096: true, 28646: true, 52694: true}

// From is the first day kept at now.
func From(now time.Time) killmail.Day {
	return killmail.DayOf(now.UTC().AddDate(0, 0, -(KeepDays - 1)))
}

// WindowStart is the first day of a window of days: the window starts at
// midnight UTC days days ago and runs to now, as Capsuleers' activity_date
// >= CURRENT_DATE - days.
func WindowStart(now time.Time, days int) killmail.Day {
	return killmail.DayOf(now.UTC().AddDate(0, 0, -days))
}

// Killmail is what the counters read of a stored record.
type Killmail struct {
	ID     int64     `json:"killmail_id"`
	Time   time.Time `json:"killmail_time"`
	System int64     `json:"solar_system_id"`
	Victim struct {
		Character   int64 `json:"character_id"`
		Corporation int64 `json:"corporation_id"`
		Alliance    int64 `json:"alliance_id"`
		Ship        int64 `json:"ship_type_id"`
		Items       []struct {
			Type int64 `json:"item_type_id"`
			Flag int   `json:"flag"`
		} `json:"items"`
	} `json:"victim"`
	Attackers []struct {
		Character   int64   `json:"character_id"`
		Corporation int64   `json:"corporation_id"`
		Alliance    int64   `json:"alliance_id"`
		Ship        int64   `json:"ship_type_id"`
		Damage      int64   `json:"damage_done"`
		Security    float64 `json:"security_status"`
	} `json:"attackers"`
	ZKB struct {
		TotalValue float64 `json:"totalValue"`
	} `json:"zkb"`
}

// Parse reads a stored record. One without a time falls on a day long
// before the days kept.
func Parse(rec []byte) (*Killmail, error) {
	var k Killmail
	if err := json.Unmarshal(rec, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// Day is the killmail's UTC day.
func (k *Killmail) Day() killmail.Day { return killmail.DayOf(k.Time) }

func valid(id int64) bool { return id > 0 && id <= math.MaxUint32 }

// attacker is one character among the attackers: its first entry, with the
// damage of all of them and every ship it flew.
type attacker struct {
	char, corp, alliance, damage int64
	security                     float64
	ships                        []int64
}

func (k *Killmail) attackers() []*attacker {
	var out []*attacker
	by := map[int64]*attacker{}
	for _, a := range k.Attackers {
		if !valid(a.Character) {
			continue
		}
		at := by[a.Character]
		if at == nil {
			at = &attacker{char: a.Character, corp: a.Corporation, alliance: a.Alliance, security: a.Security}
			by[a.Character] = at
			out = append(out, at)
		}
		at.damage += a.Damage
		if valid(a.Ship) && !has(at.ships, a.Ship) {
			at.ships = append(at.ships, a.Ship)
		}
	}
	return out
}

func has(s []int64, v int64) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// cynoFitted reports a cynosural field generator in a slot of the victim's
// ship (cargo and containers do not count).
func (k *Killmail) cynoFitted() bool {
	for _, it := range k.Victim.Items {
		if cynoTypes[it.Type] && it.Flag >= fittedFlagMin && it.Flag <= fittedFlagMax {
			return true
		}
	}
	return false
}

// Contribution calls add with the merge operands of a killmail, times sign
// (1 to count it, -1 to take it back).
func Contribution(k *Killmail, sign int64, add func(key, value []byte)) {
	day := k.Day()
	n := int64(len(k.Attackers))
	band := BandOf(k.System)
	var targetKind byte
	var target int64
	switch {
	case valid(k.Victim.Alliance):
		targetKind, target = Alliance, k.Victim.Alliance
	case valid(k.Victim.Corporation):
		targetKind, target = Corporation, k.Victim.Corporation
	}
	for _, a := range k.attackers() {
		c := make([]int64, NumCounters)
		c[Kills] = sign
		switch {
		case n == 1:
			c[Solo] = sign
		case n <= 5:
			c[SmallGang] = sign
		case n <= 15:
			c[MidGang] = sign
		case n <= 50:
			c[Fleet] = sign
		default:
			c[Blob] = sign
		}
		c[SumAttackers] = sign * n
		switch band {
		case BandHighsec:
			c[Highsec] = sign
			if a.security < -5 {
				c[Gank] = sign
			}
		case BandLowsec:
			c[Lowsec] = sign
		case BandNullsec:
			c[Nullsec] = sign
		case BandWSpace:
			c[WSpace] = sign
		}
		if has(a.ships, monitorType) {
			c[Monitor] = sign
		}
		if a.damage == 0 && n >= 10 {
			c[ZeroDamageFleet] = sign
		}
		if a.alliance > 0 && a.alliance == k.Victim.Alliance && a.corp != k.Victim.Corporation {
			c[Awox] = sign
		}
		add(DayKey(a.char, day), Encode(c))
		for _, ship := range a.ships {
			add(ShipKey(a.char, day, ship), Encode([]int64{sign}))
		}
		if target != 0 {
			add(TargetKey(a.char, day, targetKind, target), Encode([]int64{sign}))
		}
	}
	if v := k.Victim.Character; valid(v) {
		c := make([]int64, NumCounters)
		c[Losses] = sign
		if k.ZKB.TotalValue < cheapISK {
			c[CheapDeaths] = sign
		}
		if k.cynoFitted() {
			c[CynoDeaths] = sign
		}
		add(DayKey(v, day), Encode(c))
		if valid(k.Victim.Ship) {
			add(ShipKey(v, day, k.Victim.Ship), Encode([]int64{0, sign}))
		}
	}
}

// Uses calls fn for every ship a character flew (lost false) or lost on the
// killmail, once each.
func Uses(k *Killmail, fn func(char, ship int64, lost bool)) {
	for _, a := range k.attackers() {
		for _, ship := range a.ships {
			fn(a.char, ship, false)
		}
	}
	if valid(k.Victim.Character) && valid(k.Victim.Ship) {
		fn(k.Victim.Character, k.Victim.Ship, true)
	}
}

// Encode writes a vector of sums as zigzag varints, without its trailing
// zeros: the merger pads a shorter operand.
func Encode(v []int64) []byte {
	n := len(v)
	for n > 0 && v[n-1] == 0 {
		n--
	}
	b := make([]byte, 0, n+2)
	for _, x := range v[:n] {
		b = binary.AppendVarint(b, x)
	}
	return b
}

// Decode adds a vector of sums to into, which it may extend.
func Decode(b []byte, into []int64) ([]int64, error) {
	for i := 0; len(b) > 0; i++ {
		x, n := binary.Varint(b)
		if n <= 0 {
			return into, errors.New("intel: bad value")
		}
		b = b[n:]
		if i == len(into) {
			into = append(into, 0)
		}
		into[i] += x
	}
	return into, nil
}

// Key builders.

// CharPrefix is the start of a character's keys in one family.
func CharPrefix(family byte, char int64) []byte {
	k := make([]byte, 5)
	k[0] = family
	binary.BigEndian.PutUint32(k[1:], uint32(char))
	return k
}

// DayKey is the key of a character's day.
func DayKey(char int64, day killmail.Day) []byte {
	return binary.BigEndian.AppendUint32(CharPrefix(PrefixDays, char), uint32(day))
}

// DayStart is where a character's keys of one family from day on start.
func DayStart(family byte, char int64, day killmail.Day) []byte {
	return binary.BigEndian.AppendUint32(CharPrefix(family, char), uint32(day))
}

// ShipKey is the key of a ship of a character's day.
func ShipKey(char int64, day killmail.Day, ship int64) []byte {
	return binary.BigEndian.AppendUint32(DayStart(PrefixShips, char, day), uint32(ship))
}

// TargetKey is the key of a target of a character's day.
func TargetKey(char int64, day killmail.Day, kind byte, entity int64) []byte {
	k := make([]byte, 14)
	copy(k, DayStart(PrefixTargets, char, day))
	k[9] = kind
	binary.BigEndian.PutUint32(k[10:], uint32(entity))
	return k
}

// LastKey is the key of a character's ship's last use and loss.
func LastKey(char, ship int64) []byte {
	return binary.BigEndian.AppendUint32(CharPrefix(PrefixLast, char), uint32(ship))
}

// KeyDay is the day of a j, l or o key; ok is false for another key.
func KeyDay(k []byte) (killmail.Day, bool) {
	if len(k) < 9 || (k[0] != PrefixDays && k[0] != PrefixShips && k[0] != PrefixTargets) {
		return 0, false
	}
	return killmail.Day(binary.BigEndian.Uint32(k[5:9])), true
}

// Last is a ship's last use as an attacker and last loss by a character:
// killmail IDs and times (Unix seconds), zero when there is none.
type Last struct {
	UsedAt, UsedID int64
	LostAt, LostID int64
}

// Note records a use or loss and reports whether it was newer, by time and
// then by ID.
func (l *Last) Note(at, id int64, lost bool) bool {
	t, i := &l.UsedAt, &l.UsedID
	if lost {
		t, i = &l.LostAt, &l.LostID
	}
	if at < *t || at == *t && id <= *i {
		return false
	}
	*t, *i = at, id
	return true
}

// Encode writes the L value.
func (l Last) Encode() []byte {
	b := make([]byte, 24)
	binary.BigEndian.PutUint32(b[0:], uint32(l.UsedAt))
	binary.BigEndian.PutUint64(b[4:], uint64(l.UsedID))
	binary.BigEndian.PutUint32(b[12:], uint32(l.LostAt))
	binary.BigEndian.PutUint64(b[16:], uint64(l.LostID))
	return b
}

// DecodeLast reads an L value.
func DecodeLast(b []byte) (Last, error) {
	if len(b) != 24 {
		return Last{}, errors.New("intel: bad last value")
	}
	return Last{
		UsedAt: int64(binary.BigEndian.Uint32(b[0:])), UsedID: int64(binary.BigEndian.Uint64(b[4:])),
		LostAt: int64(binary.BigEndian.Uint32(b[12:])), LostID: int64(binary.BigEndian.Uint64(b[16:])),
	}, nil
}

// Band is zKillboard's location label of a solar system.
type Band byte

const (
	BandNone Band = iota
	BandHighsec
	BandLowsec
	BandNullsec
	BandPochven
	BandWSpace
	BandDrifter
	BandAbyssal
)

type bandRun struct {
	lo, hi int32
	band   Band
}

// BandOf returns the band of a solar system, BandNone for one the SDE did
// not have when bands.go was generated.
func BandOf(system int64) Band {
	if system <= 0 || system > math.MaxInt32 {
		return BandNone
	}
	s := int32(system)
	i := sort.Search(len(bandRuns), func(i int) bool { return bandRuns[i].hi >= s })
	if i < len(bandRuns) && bandRuns[i].lo <= s {
		return bandRuns[i].band
	}
	return BandNone
}
