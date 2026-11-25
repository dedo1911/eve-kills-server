// Package wk answers like wanderer-kills 1.6.2, the service the cluster
// ran before, so its clients move over by changing a URL: Wanderer and
// wanderer-notifier through the Phoenix WebSocket, zkillbot and
// capsuleers-killfeed through the SSE stream and GET /api/v1/killmail/{id}.
// It serves on its own port, kept off the public route.
//
// The killmail shape is wanderer-kills' live one (Killmail.to_map):
// kill_time and system_id instead of killmail_time and solar_system_id,
// no items, the zkb object without href, attackerCount and
// totalDroppableValue, null keys left out, and the names it puts on
// victim and attackers. Corporation and alliance names and tickers are
// added too; wanderer-kills declared them but never filled them in.
package wk

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/names"
)

// record is the part of a stored killmail the shape reads.
type record struct {
	ID       int64     `json:"killmail_id"`
	Time     time.Time `json:"killmail_time"`
	SystemID int64     `json:"solar_system_id"`
	Victim   struct {
		AllianceID    int64           `json:"alliance_id"`
		CharacterID   int64           `json:"character_id"`
		CorporationID int64           `json:"corporation_id"`
		DamageTaken   int64           `json:"damage_taken"`
		Position      json.RawMessage `json:"position"`
		ShipTypeID    int64           `json:"ship_type_id"`
	} `json:"victim"`
	Attackers []struct {
		AllianceID     int64       `json:"alliance_id"`
		CharacterID    int64       `json:"character_id"`
		CorporationID  int64       `json:"corporation_id"`
		DamageDone     int64       `json:"damage_done"`
		FinalBlow      bool        `json:"final_blow"`
		SecurityStatus json.Number `json:"security_status"`
		ShipTypeID     int64       `json:"ship_type_id"`
		WeaponTypeID   int64       `json:"weapon_type_id"`
	} `json:"attackers"`
	ZKB map[string]json.RawMessage `json:"zkb"`
}

// Fields are in alphabetical order, as Jason wrote wanderer-kills' maps.
type victim struct {
	AllianceID        int64           `json:"alliance_id,omitempty"`
	AllianceName      string          `json:"alliance_name,omitempty"`
	AllianceTicker    string          `json:"alliance_ticker,omitempty"`
	CharacterID       int64           `json:"character_id,omitempty"`
	CharacterName     string          `json:"character_name,omitempty"`
	CorporationID     int64           `json:"corporation_id,omitempty"`
	CorporationName   string          `json:"corporation_name,omitempty"`
	CorporationTicker string          `json:"corporation_ticker,omitempty"`
	DamageTaken       int64           `json:"damage_taken"`
	Position          json.RawMessage `json:"position,omitempty"`
	ShipName          string          `json:"ship_name,omitempty"`
	ShipTypeID        int64           `json:"ship_type_id,omitempty"`
}

type attacker struct {
	AllianceID        int64        `json:"alliance_id,omitempty"`
	AllianceName      string       `json:"alliance_name,omitempty"`
	AllianceTicker    string       `json:"alliance_ticker,omitempty"`
	CharacterID       int64        `json:"character_id,omitempty"`
	CharacterName     string       `json:"character_name,omitempty"`
	CorporationID     int64        `json:"corporation_id,omitempty"`
	CorporationName   string       `json:"corporation_name,omitempty"`
	CorporationTicker string       `json:"corporation_ticker,omitempty"`
	DamageDone        int64        `json:"damage_done"`
	FinalBlow         bool         `json:"final_blow"`
	SecurityStatus    *json.Number `json:"security_status,omitempty"`
	ShipName          string       `json:"ship_name,omitempty"`
	ShipTypeID        int64        `json:"ship_type_id,omitempty"`
	WeaponTypeID      int64        `json:"weapon_type_id,omitempty"`
}

type wkKillmail struct {
	AttackerCount int                        `json:"attacker_count"`
	Attackers     []attacker                 `json:"attackers"`
	KillTime      string                     `json:"kill_time"`
	KillmailID    int64                      `json:"killmail_id"`
	SystemID      int64                      `json:"system_id"`
	Victim        victim                     `json:"victim"`
	ZKB           map[string]json.RawMessage `json:"zkb"`
}

// zkbKeys are the zkb fields wanderer-kills passed on.
var zkbKeys = []string{"awox", "destroyedValue", "droppedValue", "fittedValue", "hash", "labels",
	"locationID", "npc", "points", "solo", "totalValue"}

// Shaped is a killmail in wanderer-kills' shape, with what the filters of
// the stream and the channel need.
type Shaped struct {
	ID       int64
	SystemID int64
	Time     time.Time
	// Characters are the character IDs of the victim and the attackers.
	Characters []int64
	JSON       []byte
}

// parse reads a stored record.
func parse(rec []byte) (*record, error) {
	var r record
	if err := json.Unmarshal(rec, &r); err != nil {
		return nil, fmt.Errorf("wk: %w", err)
	}
	if r.ID <= 0 {
		return nil, fmt.Errorf("wk: record without killmail_id")
	}
	return &r, nil
}

// ids lists the entity and type IDs a record needs names for.
func (r *record) ids() (entities, types []int64) {
	add := func(char, corp, alli, ship int64) {
		for _, id := range []int64{char, corp, alli} {
			if id > 0 {
				entities = append(entities, id)
			}
		}
		if ship > 0 {
			types = append(types, ship)
		}
	}
	add(r.Victim.CharacterID, r.Victim.CorporationID, r.Victim.AllianceID, r.Victim.ShipTypeID)
	for _, a := range r.Attackers {
		add(a.CharacterID, a.CorporationID, a.AllianceID, a.ShipTypeID)
	}
	return entities, types
}

// shape builds the wanderer-kills killmail from a record and the names
// known for it.
func (r *record) shape(ents map[int64]names.Entity, types map[int64]string) (*Shaped, error) {
	name := func(id int64) (string, string) {
		e := ents[id]
		return e.Name, e.Ticker
	}
	k := wkKillmail{
		AttackerCount: len(r.Attackers),
		Attackers:     make([]attacker, 0, len(r.Attackers)),
		KillTime:      r.Time.UTC().Format(time.RFC3339),
		KillmailID:    r.ID,
		SystemID:      r.SystemID,
		ZKB:           map[string]json.RawMessage{},
	}
	v := r.Victim
	k.Victim = victim{
		AllianceID: v.AllianceID, CharacterID: v.CharacterID, CorporationID: v.CorporationID,
		DamageTaken: v.DamageTaken, ShipTypeID: v.ShipTypeID, ShipName: types[v.ShipTypeID],
	}
	if len(v.Position) > 0 && string(v.Position) != "null" {
		k.Victim.Position = v.Position
	}
	k.Victim.CharacterName, _ = name(v.CharacterID)
	k.Victim.CorporationName, k.Victim.CorporationTicker = name(v.CorporationID)
	k.Victim.AllianceName, k.Victim.AllianceTicker = name(v.AllianceID)
	chars := []int64{}
	if v.CharacterID > 0 {
		chars = append(chars, v.CharacterID)
	}
	for _, a := range r.Attackers {
		x := attacker{
			AllianceID: a.AllianceID, CharacterID: a.CharacterID, CorporationID: a.CorporationID,
			DamageDone: a.DamageDone, FinalBlow: a.FinalBlow, ShipTypeID: a.ShipTypeID,
			WeaponTypeID: a.WeaponTypeID, ShipName: types[a.ShipTypeID],
		}
		if a.SecurityStatus != "" {
			ss := a.SecurityStatus
			x.SecurityStatus = &ss
		}
		x.CharacterName, _ = name(a.CharacterID)
		x.CorporationName, x.CorporationTicker = name(a.CorporationID)
		x.AllianceName, x.AllianceTicker = name(a.AllianceID)
		if a.CharacterID > 0 {
			chars = append(chars, a.CharacterID)
		}
		k.Attackers = append(k.Attackers, x)
	}
	for _, key := range zkbKeys {
		if v, ok := r.ZKB[key]; ok && string(v) != "null" {
			k.ZKB[key] = v
		}
	}
	b, err := json.Marshal(k)
	if err != nil {
		return nil, err
	}
	return &Shaped{ID: r.ID, SystemID: r.SystemID, Time: r.Time, Characters: chars, JSON: b}, nil
}

// Shaper turns stored records into wanderer-kills killmails with names.
type Shaper struct {
	Names *names.Resolver
}

// Shape converts records, looking their names up together until ctx is
// done; names not known by then are left out. A record that does not parse
// is skipped.
func (s *Shaper) Shape(ctx context.Context, recs [][]byte) []*Shaped {
	parsed := make([]*record, 0, len(recs))
	var ents, types []int64
	for _, rec := range recs {
		r, err := parse(rec)
		if err != nil {
			continue
		}
		e, t := r.ids()
		ents = append(ents, e...)
		types = append(types, t...)
		parsed = append(parsed, r)
	}
	var known map[int64]names.Entity
	var typeNames map[int64]string
	if s.Names != nil {
		known = s.Names.Entities(ctx, ents)
		typeNames = s.Names.Types(ctx, types)
	}
	out := make([]*Shaped, 0, len(parsed))
	for _, r := range parsed {
		if sh, err := r.shape(known, typeNames); err == nil {
			out = append(out, sh)
		}
	}
	return out
}
