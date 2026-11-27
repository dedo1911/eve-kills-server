package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/names"
	"github.com/dedo1911/eve-kills-server/internal/stats"
)

// Namer names the IDs of the lists; without one they carry IDs only.
type Namer interface {
	Entities(ctx context.Context, ids []int64) map[int64]names.Entity
	Types(ctx context.Context, ids []int64) map[int64]string
}

// nameTimeout bounds the name lookups of one answer: past it the names
// not cached are left out.
const nameTimeout = 2 * time.Second

// recentDays is the window of recentStats.
const recentDays = 90

// alltimeRoutes serves the all-time statistics, in the shape of eve-kill's
// /stats/alltime so a client can switch by changing the base URL.
func (s *Server) alltimeRoutes() {
	for _, e := range entityKinds {
		s.handle("GET /v1/"+e.path+"/{id}/stats/alltime", e.path+"_alltime", s.alltime(e))
		s.handle("GET /v1/"+e.path+"/stats/alltime", e.path+"_alltime", s.alltimeBatch(e))
		s.handle("POST /v1/"+e.path+"/stats/alltime", e.path+"_alltime", s.alltimeBatch(e))
	}
}

// The rows of the lists, with eve-kill's field names.
type topShip struct {
	Kills  int64  `json:"kills"`
	Losses int64  `json:"losses"`
	Name   string `json:"ship_name,omitempty"`
	Ship   int64  `json:"ship_type_id"`
}

type topSystem struct {
	Kills  int64  `json:"kills"`
	Losses int64  `json:"losses"`
	System int64  `json:"solar_system_id"`
	Name   string `json:"system_name,omitempty"`
}

type topMember struct {
	Character    int64   `json:"character_id"`
	ISKDestroyed float64 `json:"isk_destroyed"`
	ISKLost      float64 `json:"isk_lost"`
	Kills        int64   `json:"kills"`
	Losses       int64   `json:"losses"`
	Name         string  `json:"name,omitempty"`
}

type recentStats struct {
	Days         int     `json:"days"`
	Kills        int64   `json:"kills"`
	Losses       int64   `json:"losses"`
	ISKDestroyed float64 `json:"isk_destroyed"`
	ISKLost      float64 `json:"isk_lost"`
}

// alltimeStats is one entity's statistics. The ID field's name depends on
// the kind, so the struct is written as a map.
func (s *Server) alltimeStats(ctx context.Context, e entityKind, id int64, lists bool) (map[string]any, error) {
	t, _, err := s.store.StatsTotals(byte(e.kind), id)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	r, err := s.store.StatsRecent(byte(e.kind), id, now.AddDate(0, 0, -(recentDays-1)), now)
	if err != nil {
		return nil, err
	}
	iskD, iskL := float64(t[stats.ISKDestroyed])/100, float64(t[stats.ISKLost])/100
	out := map[string]any{
		strings.TrimSuffix(e.path, "s") + "_id": id,
		"period":                                "alltime",
		"kills":                                 t[stats.Kills],
		"losses":                                t[stats.Losses],
		"isk_destroyed":                         iskD,
		"isk_lost":                              iskL,
		"efficiency":                            percent(float64(t[stats.Kills]), float64(t[stats.Losses])),
		"isk_efficiency":                        percent(iskD, iskL),
		"damage_dealt":                          t[stats.DamageDealt],
		"damage_taken":                          t[stats.DamageTaken],
		"final_blows":                           t[stats.FinalBlows],
		"solo_kills":                            t[stats.SoloKills],
		"npc_losses":                            t[stats.NPCLosses],
		"points":                                t[stats.Points],
		"recentStats": recentStats{
			Days: recentDays, Kills: r[stats.RecentKills], Losses: r[stats.RecentLosses],
			ISKDestroyed: float64(r[stats.RecentISKDestroyed]) / 100, ISKLost: float64(r[stats.RecentISKLost]) / 100,
		},
	}
	if lists {
		if err := s.addLists(ctx, out, e, id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// addLists adds the ten most used ships and systems, and for a
// corporation or an alliance its ten members with the most kills while in
// it, named when the Namer can.
func (s *Server) addLists(ctx context.Context, out map[string]any, e entityKind, id int64) error {
	ships, err := s.store.StatsTop(stats.PrefixShips, byte(e.kind), id, 10)
	if err != nil {
		return err
	}
	systems, err := s.store.StatsTop(stats.PrefixSystems, byte(e.kind), id, 10)
	if err != nil {
		return err
	}
	var members []stats.Top
	if e.kind != 1 { // corporations and alliances
		if members, err = s.store.StatsTop(stats.PrefixMembers, byte(e.kind), id, 10); err != nil {
			return err
		}
	}
	shipNames, entities := map[int64]string{}, map[int64]names.Entity{}
	if s.names != nil {
		ctx, cancel := context.WithTimeout(ctx, nameTimeout)
		defer cancel()
		var typeIDs, entityIDs []int64
		for _, r := range ships {
			typeIDs = append(typeIDs, r.ID)
		}
		for _, r := range append(append([]stats.Top(nil), systems...), members...) {
			entityIDs = append(entityIDs, r.ID)
		}
		shipNames = s.names.Types(ctx, typeIDs)
		entities = s.names.Entities(ctx, entityIDs)
	}
	ts := make([]topShip, len(ships))
	for i, r := range ships {
		ts[i] = topShip{Kills: r.Kills, Losses: r.Losses, Ship: r.ID, Name: shipNames[r.ID]}
	}
	sy := make([]topSystem, len(systems))
	for i, r := range systems {
		sy[i] = topSystem{Kills: r.Kills, Losses: r.Losses, System: r.ID, Name: entities[r.ID].Name}
	}
	out["topShips"], out["topSystems"] = ts, sy
	if e.kind != 1 {
		tm := make([]topMember, len(members))
		for i, r := range members {
			tm[i] = topMember{Character: r.ID, Kills: r.Kills, Losses: r.Losses, Name: entities[r.ID].Name,
				ISKDestroyed: float64(r.ISKDestroyed) / 100, ISKLost: float64(r.ISKLost) / 100}
		}
		out["topMembers"] = tm
	}
	return nil
}

// percent is a/(a+b) in whole percent, 0 with nothing.
func percent(a, b float64) int64 {
	if a+b <= 0 {
		return 0
	}
	return int64(math.Round(100 * a / (a + b)))
}

// statsComplete reports whether the statistics cover the whole archive with
// its values: the history import finished a pass, the stats backfill and
// the value pass are done.
func (s *Server) statsComplete() bool {
	if !s.store.StatsState().Done {
		return false
	}
	if vst, err := s.store.ValuesState(); err != nil || !vst.Done {
		return false
	}
	_, ok, err := s.store.HistorySynced()
	return err == nil && ok
}

// alltime answers one entity's all-time statistics with its ten most used
// ships and systems.
func (s *Server) alltime(e entityKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := entityID(w, r.PathValue("id"))
		if !ok {
			return
		}
		out, err := s.alltimeStats(r.Context(), e, id, true)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out["complete"] = s.statsComplete()
		w.Header().Set("Cache-Control", "public, max-age=60")
		writeJSON(w, http.StatusOK, out)
	}
}

// alltimeBatch answers the statistics of up to MaxStatsIDs entities, without
// the lists. GET takes ids=1,2,3, POST {"ids": [...]}.
func (s *Server) alltimeBatch(e entityKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var ids []int64
		if r.Method == http.MethodPost {
			var body struct {
				IDs []int64 `json:"ids"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
				writeError(w, http.StatusBadRequest, `body: want {"ids": [...]}`)
				return
			}
			ids = body.IDs
		} else {
			for _, part := range strings.Split(r.URL.Query().Get("ids"), ",") {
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
		}
		if len(ids) == 0 {
			writeError(w, http.StatusBadRequest, "no ids")
			return
		}
		if len(ids) > MaxStatsIDs {
			writeError(w, http.StatusBadRequest, "at most "+strconv.Itoa(MaxStatsIDs)+" ids per request")
			return
		}
		out := map[string]any{}
		for _, id := range ids {
			if id <= 0 || id > math.MaxUint32 {
				writeError(w, http.StatusBadRequest, "bad id "+strconv.FormatInt(id, 10))
				return
			}
			st, err := s.alltimeStats(r.Context(), e, id, false)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			out[strconv.FormatInt(id, 10)] = st
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"ids": out, "complete": s.statsComplete()})
	}
}
