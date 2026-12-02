// Package killmail builds the records the server stores and serves: CCP's
// killmail as ESI returns it, with zKillboard's metadata added as a last
// "zkb" field. That is the element of https://zkillboard.com/api/killID/{id}/
// without the array around it, and without names or other ESI lookups.
package killmail

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Day is a UTC calendar date written as the number yyyymmdd (20261124), the
// way R2Z2 names its daily history files.
type Day uint32

// ParseDay reads "20261124".
func ParseDay(s string) (Day, error) {
	if len(s) != 8 {
		return 0, fmt.Errorf("day %q: want YYYYMMDD", s)
	}
	t, err := time.Parse("20060102", s)
	if err != nil {
		return 0, fmt.Errorf("day %q: want YYYYMMDD", s)
	}
	return DayOf(t), nil
}

// DayOf returns the UTC day of t.
func DayOf(t time.Time) Day {
	y, m, d := t.UTC().Date()
	return Day(y*10000 + int(m)*100 + d)
}

// String writes the day as YYYYMMDD.
func (d Day) String() string { return fmt.Sprintf("%08d", uint32(d)) }

// Time returns midnight UTC of the day.
func (d Day) Time() time.Time {
	return time.Date(int(d/10000), time.Month(d/100%100), int(d%100), 0, 0, 0, 0, time.UTC)
}

// MarshalJSON writes the day as the string "YYYYMMDD".
func (d Day) MarshalJSON() ([]byte, error) { return []byte(`"` + d.String() + `"`), nil }

// Info is what the store needs from a killmail to index it.
type Info struct {
	ID   int64
	Time time.Time
	Day  Day
}

// Inspect reads the killmail ID and time from an ESI killmail.
func Inspect(esi []byte) (Info, error) {
	var k struct {
		ID   int64     `json:"killmail_id"`
		Time time.Time `json:"killmail_time"`
	}
	if err := json.Unmarshal(esi, &k); err != nil {
		return Info{}, fmt.Errorf("killmail: %w", err)
	}
	if k.ID <= 0 {
		return Info{}, errors.New("killmail: no killmail_id")
	}
	if k.Time.IsZero() {
		return Info{}, fmt.Errorf("killmail %d: no killmail_time", k.ID)
	}
	return Info{ID: k.ID, Time: k.Time, Day: DayOf(k.Time)}, nil
}

// Party is a character with its corporation and alliance, as the victim or
// one attacker of a killmail, and the ship type it flew. A zero ID is
// absent: NPCs have no character, structures no character, many
// corporations no alliance.
type Party struct {
	Character   int64 `json:"character_id"`
	Corporation int64 `json:"corporation_id"`
	Alliance    int64 `json:"alliance_id"`
	Ship        int64 `json:"ship_type_id"`
}

// Parties are who was on a killmail, when and where.
type Parties struct {
	Time      time.Time `json:"killmail_time"`
	System    int64     `json:"solar_system_id"`
	Victim    Party     `json:"victim"`
	Attackers []Party   `json:"attackers"`
}

// ReadParties reads the time, the solar system, the victim and the
// attackers of an ESI killmail or a stored record.
func ReadParties(rec []byte) (Parties, error) {
	var p Parties
	if err := json.Unmarshal(rec, &p); err != nil {
		return Parties{}, fmt.Errorf("killmail: %w", err)
	}
	return p, nil
}

// HashZKB is the zkb object of a killmail known only from R2Z2's history
// archive, which carries the ESI killmail and its hash but none of
// zKillboard's values, labels or flags. An empty hash gives {}.
func HashZKB(hash string) []byte {
	if hash == "" {
		return []byte("{}")
	}
	return []byte(`{"hash":` + strconv.Quote(hash) + `}`)
}

// Build returns the stored record: the ESI killmail, compacted, with zkb
// added as its last field. Both must be JSON objects. Compacting makes
// every record one line, which the JSON Lines endpoints rely on.
func Build(esi, zkb []byte) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(len(esi) + len(zkb) + 8)
	if err := json.Compact(&buf, esi); err != nil {
		return nil, fmt.Errorf("killmail: esi: %w", err)
	}
	b := buf.Bytes()
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		return nil, errors.New("killmail: esi is not an object")
	}
	buf.Truncate(len(b) - 1)
	if len(b) > 2 {
		buf.WriteByte(',')
	}
	buf.WriteString(`"zkb":`)
	start := buf.Len()
	if err := json.Compact(&buf, zkb); err != nil {
		return nil, fmt.Errorf("killmail: zkb: %w", err)
	}
	if z := buf.Bytes()[start:]; len(z) < 2 || z[0] != '{' {
		return nil, errors.New("killmail: zkb is not an object")
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// ZKBOf returns the zkb object of a stored record without decoding the
// rest: Build puts it last, so it runs from the last "zkb" key to the
// record's closing brace. It returns nil for a record not shaped that way.
// The slice shares rec's memory.
func ZKBOf(rec []byte) []byte {
	const key = `"zkb":`
	i := bytes.LastIndex(rec, []byte(key))
	if i < 0 {
		return nil
	}
	z := rec[i+len(key):]
	if len(z) < 3 || z[0] != '{' || z[len(z)-2] != '}' || z[len(z)-1] != '}' {
		return nil
	}
	return z[:len(z)-1]
}

// TimeOf reads the killmail_time of an ESI killmail or a stored record. It
// looks for the field rather than decoding the attackers before it, and
// decodes the whole killmail only when that fails.
func TimeOf(rec []byte) (time.Time, error) {
	const key = `"killmail_time":"`
	if i := bytes.Index(rec, []byte(key)); i >= 0 {
		v := rec[i+len(key):]
		if j := bytes.IndexByte(v, '"'); j > 0 {
			if t, err := time.Parse(time.RFC3339Nano, string(v[:j])); err == nil {
				return t, nil
			}
		}
	}
	var k struct {
		Time time.Time `json:"killmail_time"`
	}
	if err := json.Unmarshal(rec, &k); err != nil {
		return time.Time{}, fmt.Errorf("killmail: %w", err)
	}
	return k.Time, nil
}

// Split takes a stored record apart again: the ESI killmail without zkb,
// and the zkb object. CCP sends the ESI fields in alphabetical order, and
// encoding/json writes a map in the same order, so the ESI part comes out
// as it came in.
func Split(rec []byte) (esi, zkb []byte, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rec, &fields); err != nil {
		return nil, nil, fmt.Errorf("killmail: %w", err)
	}
	zkb = fields["zkb"]
	if zkb == nil {
		zkb = []byte("{}")
	}
	delete(fields, "zkb")
	esi, err = json.Marshal(fields)
	if err != nil {
		return nil, nil, err
	}
	return esi, zkb, nil
}
