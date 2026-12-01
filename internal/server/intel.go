package server

import (
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/intel"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// MaxIntelIDs is how many characters one intel request takes: Capsuleers
// scans a local channel or a fleet of up to 250 in one go.
const MaxIntelIDs = 250

// Lengths of the lists of an intel answer.
const (
	intelTargets   = 10
	intelLastShips = 5
)

func (s *Server) intelRoutes() {
	s.handle("GET /v1/characters/intel", "characters_intel", s.intel)
	s.handle("POST /v1/characters/intel", "characters_intel", s.intel)
	// The series of the codes that alerts watch exist from the start.
	for _, code := range []string{"200", "400", "500"} {
		s.metrics.requests.WithLabelValues("characters_intel", code)
	}
}

type intelShip struct {
	ShipTypeID int64 `json:"ship_type_id"`
	Flown      int64 `json:"flown"`
	Lost       int64 `json:"lost"`
}

type intelTarget struct {
	Kind  string `json:"kind"`
	ID    int64  `json:"id"`
	Kills int64  `json:"kills"`
}

type intelLastShip struct {
	ShipTypeID         int64      `json:"ship_type_id"`
	Kills              int64      `json:"kills"`
	LastUsedKillmailID int64      `json:"last_used_killmail_id"`
	LastUsedAt         time.Time  `json:"last_used_at"`
	LastLossKillmailID *int64     `json:"last_loss_killmail_id"`
	LastLossAt         *time.Time `json:"last_loss_at"`
}

type intelCharacter struct {
	HasData   bool             `json:"has_data"`
	Counts    map[string]int64 `json:"counts"`
	Ships     []intelShip      `json:"ships"`
	Targets   []intelTarget    `json:"targets"`
	LastShips []intelLastShip  `json:"last_ships"`
}

// intel answers Pilot Intel for up to MaxIntelIDs characters over the last
// days days (90 by default): GET takes ids=1,2,3&days=30, POST {"ids":
// [...], "days": 30}.
func (s *Server) intel(w http.ResponseWriter, r *http.Request) {
	var ids []int64
	days := intel.MaxDays
	if r.Method == http.MethodPost {
		var body struct {
			IDs  []int64 `json:"ids"`
			Days *int    `json:"days"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, `body: want {"ids": [...], "days": 90}`)
			return
		}
		ids = body.IDs
		if body.Days != nil {
			days = *body.Days
		}
	} else {
		q := r.URL.Query()
		for _, part := range strings.Split(q.Get("ids"), ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad id "+strconv.Quote(part))
				return
			}
			ids = append(ids, id)
		}
		if v := q.Get("days"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				writeError(w, http.StatusBadRequest, "days: want 1 to "+strconv.Itoa(intel.MaxDays))
				return
			}
			days = n
		}
	}
	if days < 1 || days > intel.MaxDays {
		writeError(w, http.StatusBadRequest, "days: want 1 to "+strconv.Itoa(intel.MaxDays))
		return
	}
	if len(ids) == 0 {
		writeError(w, http.StatusBadRequest, "no ids")
		return
	}
	if len(ids) > MaxIntelIDs {
		writeError(w, http.StatusBadRequest, "at most "+strconv.Itoa(MaxIntelIDs)+" ids per request")
		return
	}
	for _, id := range ids {
		if id <= 0 || id > math.MaxUint32 {
			writeError(w, http.StatusBadRequest, "bad id "+strconv.FormatInt(id, 10))
			return
		}
	}
	now := time.Now()
	from := intel.WindowStart(now, days)
	start := from.Time().Unix()
	out := map[string]intelCharacter{}
	for _, id := range ids {
		key := strconv.FormatInt(id, 10)
		if _, done := out[key]; done {
			continue
		}
		p, err := s.store.Intel(id, from)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out[key] = intelOf(p, start)
	}
	w.Header().Set("Cache-Control", "no-store")
	body := s.compressed(w, r, "application/json")
	json.NewEncoder(body).Encode(map[string]any{
		"days":       days,
		"from":       from,
		"complete":   s.store.IntelState().Done,
		"characters": out,
	})
	body.Close()
}

// intelOf shapes a character's window; start is its first second.
func intelOf(p store.IntelPilot, start int64) intelCharacter {
	c := intelCharacter{
		HasData:   len(p.Ships) > 0,
		Counts:    make(map[string]int64, intel.NumCounters),
		Ships:     []intelShip{},
		Targets:   []intelTarget{},
		LastShips: []intelLastShip{},
	}
	for i, name := range intel.Names {
		c.Counts[name] = p.Counts[i]
		if p.Counts[i] != 0 {
			c.HasData = true
		}
	}
	for _, sh := range p.Ships {
		c.Ships = append(c.Ships, intelShip{ShipTypeID: sh.Ship, Flown: sh.Flown, Lost: sh.Lost})
	}
	sort.SliceStable(c.Ships, func(i, j int) bool {
		a, b := c.Ships[i], c.Ships[j]
		if a.Flown != b.Flown {
			return a.Flown > b.Flown
		}
		return a.Lost > b.Lost
	})
	for i, t := range p.Targets {
		if i == intelTargets {
			break
		}
		kind := "corporation"
		if t.Kind == intel.Alliance {
			kind = "alliance"
		}
		c.Targets = append(c.Targets, intelTarget{Kind: kind, ID: t.ID, Kills: t.Kills})
	}
	// The ships flown in the window, the most recently used first: the
	// last use is the newest ever, so it is in the window when it is not
	// before its start.
	type used struct {
		ship  store.IntelShip
		last  intel.Last
		order [2]int64
	}
	var recent []used
	for _, sh := range p.Ships {
		l, ok := p.Last[sh.Ship]
		if sh.Flown > 0 && ok && l.UsedID != 0 && l.UsedAt >= start {
			recent = append(recent, used{sh, l, [2]int64{l.UsedAt, l.UsedID}})
		}
	}
	sort.Slice(recent, func(i, j int) bool {
		a, b := recent[i].order, recent[j].order
		return a[0] > b[0] || a[0] == b[0] && a[1] > b[1]
	})
	for i, u := range recent {
		if i == intelLastShips {
			break
		}
		ls := intelLastShip{
			ShipTypeID:         u.ship.Ship,
			Kills:              u.ship.Flown,
			LastUsedKillmailID: u.last.UsedID,
			LastUsedAt:         time.Unix(u.last.UsedAt, 0).UTC(),
		}
		if u.last.LostID != 0 && u.last.LostAt >= start {
			id, at := u.last.LostID, time.Unix(u.last.LostAt, 0).UTC()
			ls.LastLossKillmailID, ls.LastLossAt = &id, &at
		}
		c.LastShips = append(c.LastShips, ls)
	}
	return c
}
