// Package stats keeps kill statistics per character, corporation and
// alliance, the ones eve-kill serves as /stats/alltime: kills, losses, ISK,
// damage, final blows, solo kills, NPC losses, points, the most used ships
// and systems, and the last 90 days.
//
// Every number is a sum, so every killmail adds to them with Pebble merge
// operands written in the batch that stores the killmail: no read, and a
// crash loses nothing. A killmail stored again (the live feed's copy, or
// the archive's with computed values) subtracts its old contribution and
// adds the new one.
//
// Keys, integers big-endian:
//
//	t <kind:1> <entity:4>                  totals: kills, losses, ISK destroyed and lost
//	                                       (cents), damage dealt and taken, final
//	                                       blows, solo kills, NPC losses, points
//	r <day:4> <kind:1> <entity:4>          one day's kills, losses and ISK, kept 100 days
//	u <kind:1> <entity:4> <ship:4>         kills and losses by ship type
//	y <kind:1> <entity:4> <system:4>       kills and losses by solar system
//	w <kind:1> <entity:4> <character:4>    a corporation's or alliance's members: their
//	                                       kills, losses and ISK while in it
//
// Values are zigzag varints, summed element by element.
package stats

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
)

// Kinds of entity, the same numbers as the participant index.
const (
	Character   byte = 1
	Corporation byte = 2
	Alliance    byte = 3
)

// Key prefixes.
const (
	PrefixTotals  = 't'
	PrefixRecent  = 'r'
	PrefixShips   = 'u'
	PrefixSystems = 'y'
	PrefixMembers = 'w'
)

// Totals fields.
const (
	Kills = iota
	Losses
	ISKDestroyed // cents
	ISKLost      // cents
	DamageDealt
	DamageTaken
	FinalBlows
	SoloKills
	NPCLosses
	Points
	totalsLen
)

// Recent fields.
const (
	RecentKills = iota
	RecentLosses
	RecentISKDestroyed
	RecentISKLost
	recentLen
)

// RecentDays is how many days the recent buckets are kept: the 90 days
// served and a margin.
const RecentDays = 100

// Merger sums the values element by element. Its name is Pebble's default
// merger's because Pebble refuses to open a database with another one than
// it was created with, and this one was created with the default; nothing
// was ever merged into it before this merger existed.
var Merger = &pebble.Merger{
	Name: "pebble.concatenate",
	Merge: func(key, value []byte) (pebble.ValueMerger, error) {
		m := &sum{}
		return m, m.add(value)
	},
}

type sum struct{ v []int64 }

func (s *sum) add(b []byte) error {
	for i := 0; len(b) > 0; i++ {
		x, n := binary.Varint(b)
		if n <= 0 {
			return errors.New("stats: bad value")
		}
		b = b[n:]
		if i == len(s.v) {
			s.v = append(s.v, 0)
		}
		s.v[i] += x
	}
	return nil
}

func (s *sum) MergeNewer(value []byte) error { return s.add(value) }
func (s *sum) MergeOlder(value []byte) error { return s.add(value) }
func (s *sum) Finish(bool) ([]byte, io.Closer, error) {
	return Encode(s.v), nil, nil
}

// Encode writes a vector of sums.
func Encode(v []int64) []byte {
	b := make([]byte, 0, len(v)*3)
	for _, x := range v {
		b = binary.AppendVarint(b, x)
	}
	return b
}

// Decode reads a vector of sums, padded to n with zeros.
func Decode(b []byte, n int) ([]int64, error) {
	s := &sum{v: make([]int64, 0, n)}
	if err := s.add(b); err != nil {
		return nil, err
	}
	for len(s.v) < n {
		s.v = append(s.v, 0)
	}
	return s.v, nil
}

// Key builders.

func entityKey(prefix, kind byte, entity int64, extra ...uint32) []byte {
	k := make([]byte, 6, 6+4*len(extra))
	k[0], k[1] = prefix, kind
	binary.BigEndian.PutUint32(k[2:], uint32(entity))
	for _, e := range extra {
		k = binary.BigEndian.AppendUint32(k, e)
	}
	return k
}

// TotalsKey is the key of an entity's totals.
func TotalsKey(kind byte, entity int64) []byte { return entityKey(PrefixTotals, kind, entity) }

// RecentKey is the key of an entity's day.
func RecentKey(day killmail.Day, kind byte, entity int64) []byte {
	k := make([]byte, 10)
	k[0] = PrefixRecent
	binary.BigEndian.PutUint32(k[1:], uint32(day))
	k[5] = kind
	binary.BigEndian.PutUint32(k[6:], uint32(entity))
	return k
}

// ListPrefix is the key prefix of one of an entity's lists (PrefixShips,
// PrefixSystems, PrefixMembers).
func ListPrefix(list, kind byte, entity int64) []byte { return entityKey(list, kind, entity) }

// record is what a contribution reads of a stored killmail.
type record struct {
	Time   time.Time `json:"killmail_time"`
	System int64     `json:"solar_system_id"`
	Victim struct {
		Character   int64 `json:"character_id"`
		Corporation int64 `json:"corporation_id"`
		Alliance    int64 `json:"alliance_id"`
		Ship        int64 `json:"ship_type_id"`
		DamageTaken int64 `json:"damage_taken"`
	} `json:"victim"`
	Attackers []struct {
		Character   int64 `json:"character_id"`
		Corporation int64 `json:"corporation_id"`
		Alliance    int64 `json:"alliance_id"`
		Ship        int64 `json:"ship_type_id"`
		FinalBlow   bool  `json:"final_blow"`
		Damage      int64 `json:"damage_done"`
	} `json:"attackers"`
	ZKB struct {
		TotalValue float64 `json:"totalValue"`
		Points     int64   `json:"points"`
		NPC        bool    `json:"npc"`
		Solo       bool    `json:"solo"`
	} `json:"zkb"`
}

// side is what one entity did on one killmail.
type side struct {
	damage    int64
	finalBlow bool
	ships     map[int64]bool
}

// Contribution calls add with the merge operands of a stored killmail,
// times sign (1 to add it, -1 to take it back). Days before recentFrom get
// no recent bucket.
func Contribution(rec []byte, sign int64, recentFrom killmail.Day, add func(key, value []byte)) error {
	var r record
	if err := json.Unmarshal(rec, &r); err != nil {
		return err
	}
	day := killmail.DayOf(r.Time)
	recent := day >= recentFrom
	isk := int64(math.Round(r.ZKB.TotalValue * 100))
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}

	// Who killed: each entity once, with its members' damage, final blow
	// and ships.
	var attackers [4]map[int64]*side // by kind
	for _, a := range r.Attackers {
		for kind, id := range [4]int64{0, a.Character, a.Corporation, a.Alliance} {
			if kind == 0 || id <= 0 || id > math.MaxUint32 {
				continue
			}
			if attackers[kind] == nil {
				attackers[kind] = map[int64]*side{}
			}
			s := attackers[kind][id]
			if s == nil {
				s = &side{ships: map[int64]bool{}}
				attackers[kind][id] = s
			}
			s.damage += a.Damage
			s.finalBlow = s.finalBlow || a.FinalBlow
			if a.Ship > 0 {
				s.ships[a.Ship] = true
			}
		}
	}
	for kind := byte(1); kind <= 3; kind++ {
		for id, s := range attackers[kind] {
			t := make([]int64, totalsLen)
			t[Kills] = sign
			t[ISKDestroyed] = sign * isk
			t[DamageDealt] = sign * s.damage
			t[FinalBlows] = sign * b2i(s.finalBlow)
			t[SoloKills] = sign * b2i(r.ZKB.Solo)
			t[Points] = sign * r.ZKB.Points
			add(TotalsKey(kind, id), Encode(t))
			if recent {
				add(RecentKey(day, kind, id), Encode([]int64{sign, 0, sign * isk, 0}))
			}
			for ship := range s.ships {
				add(entityKey(PrefixShips, kind, id, uint32(ship)), Encode([]int64{sign, 0}))
			}
			if r.System > 0 {
				add(entityKey(PrefixSystems, kind, id, uint32(r.System)), Encode([]int64{sign, 0}))
			}
		}
	}
	// The members of the corporations and alliances that killed.
	members := map[[3]int64]bool{}
	for _, a := range r.Attackers {
		if a.Character <= 0 || a.Character > math.MaxUint32 {
			continue
		}
		for kind, id := range map[byte]int64{Corporation: a.Corporation, Alliance: a.Alliance} {
			k := [3]int64{int64(kind), id, a.Character}
			if id <= 0 || id > math.MaxUint32 || members[k] {
				continue
			}
			members[k] = true
			add(entityKey(PrefixMembers, kind, id, uint32(a.Character)), Encode([]int64{sign, 0, sign * isk, 0}))
		}
	}
	if c := r.Victim.Character; c > 0 && c <= math.MaxUint32 {
		for kind, id := range map[byte]int64{Corporation: r.Victim.Corporation, Alliance: r.Victim.Alliance} {
			if id > 0 && id <= math.MaxUint32 {
				add(entityKey(PrefixMembers, kind, id, uint32(c)), Encode([]int64{0, sign, 0, sign * isk}))
			}
		}
	}

	// Who died.
	for kind, id := range [4]int64{0, r.Victim.Character, r.Victim.Corporation, r.Victim.Alliance} {
		if kind == 0 || id <= 0 || id > math.MaxUint32 {
			continue
		}
		t := make([]int64, totalsLen)
		t[Losses] = sign
		t[ISKLost] = sign * isk
		t[DamageTaken] = sign * r.Victim.DamageTaken
		t[NPCLosses] = sign * b2i(r.ZKB.NPC)
		add(TotalsKey(byte(kind), id), Encode(t))
		if recent {
			add(RecentKey(day, byte(kind), id), Encode([]int64{0, sign, 0, sign * isk}))
		}
		if r.Victim.Ship > 0 {
			add(entityKey(PrefixShips, byte(kind), id, uint32(r.Victim.Ship)), Encode([]int64{0, sign}))
		}
		if r.System > 0 {
			add(entityKey(PrefixSystems, byte(kind), id, uint32(r.System)), Encode([]int64{0, sign}))
		}
	}
	return nil
}

// RecentFrom is the first day that gets a recent bucket.
func RecentFrom(now time.Time) killmail.Day {
	return killmail.DayOf(now.AddDate(0, 0, -(RecentDays - 1)))
}

// Top is one row of a list: for members also the ISK, in cents.
type Top struct {
	ID           int64
	Kills        int64
	Losses       int64
	ISKDestroyed int64
	ISKLost      int64
}

// TopOf keeps the n rows with the most kills (then losses) of a list,
// reading each key's last four bytes as the ID.
func TopOf(n int) *TopList { return &TopList{n: n} }

// TopList collects the top rows of a list.
type TopList struct {
	n    int
	rows []Top
}

// Add considers one row.
func (l *TopList) Add(key, value []byte) error {
	v, err := Decode(value, 4)
	if err != nil {
		return err
	}
	row := Top{ID: int64(binary.BigEndian.Uint32(key[len(key)-4:])), Kills: v[0], Losses: v[1], ISKDestroyed: v[2], ISKLost: v[3]}
	if row.Kills <= 0 && row.Losses <= 0 {
		return nil
	}
	i := len(l.rows)
	for i > 0 && better(row, l.rows[i-1]) {
		i--
	}
	if i >= l.n {
		return nil
	}
	l.rows = append(l.rows, Top{})
	copy(l.rows[i+1:], l.rows[i:])
	l.rows[i] = row
	if len(l.rows) > l.n {
		l.rows = l.rows[:l.n]
	}
	return nil
}

func better(a, b Top) bool {
	if a.Kills != b.Kills {
		return a.Kills > b.Kills
	}
	if a.Losses != b.Losses {
		return a.Losses > b.Losses
	}
	return a.ID < b.ID
}

// Rows returns the top rows, best first.
func (l *TopList) Rows() []Top { return l.rows }

// IsStatsKey reports whether a key belongs to the statistics.
func IsStatsKey(k []byte) bool {
	return len(k) > 0 && bytes.IndexByte([]byte{PrefixTotals, PrefixRecent, PrefixShips, PrefixSystems, PrefixMembers}, k[0]) >= 0
}
