package server

import (
	"math"
	"net/http"
	"sort"

	"github.com/dedo1911/eve-kills-server/internal/stats"
)

// historyRoutes serves an entity's history as zKillboard's entity page
// shows it: kills and losses by group of the victim's ship, and kills,
// points and ISK per month.
func (s *Server) historyRoutes() {
	for _, e := range entityKinds {
		s.handle("GET /v1/"+e.path+"/{id}/stats/history", e.path+"_history", s.history(e))
		// The series of the codes that alerts watch exist from the start.
		for _, code := range []string{"200", "400", "500"} {
			s.metrics.requests.WithLabelValues(e.path+"_history", code)
		}
	}
}

type historyGroup struct {
	GroupID int32 `json:"group_id"`
	Killed  int64 `json:"killed"`
	Lost    int64 `json:"lost"`
}

type historyMonth struct {
	Year         int     `json:"year"`
	Month        int     `json:"month"`
	Kills        int64   `json:"kills"`
	Points       int64   `json:"points"`
	ISKDestroyed float64 `json:"isk_destroyed"`
	Losses       int64   `json:"losses"`
	PointsLost   int64   `json:"points_lost"`
	ISKLost      float64 `json:"isk_lost"`
	// Efficiency is zKillboard's: ISK destroyed over ISK destroyed and lost,
	// in percent with one decimal.
	Efficiency float64 `json:"efficiency"`
	// Computed counts the month's kills and losses whose points and ISK
	// were computed here (archived killmails), not sent by zKillboard.
	Computed int64 `json:"computed"`
}

// history answers an entity's groups and months. A ship type the SDE does
// not know counts under group 0; complete is false until the monthly
// backfill, the value pass and the history import are done and the groups
// are loaded.
func (s *Server) history(e entityKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := entityID(w, r.PathValue("id"))
		if !ok {
			return
		}
		rows, err := s.store.MonthlyMonths(byte(e.kind), id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		killed, lost, err := s.store.ShipTypes(byte(e.kind), id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		var groupOf map[int32]int32
		if s.typeGroups != nil {
			groupOf = s.typeGroups()
		}
		by := map[int32]*historyGroup{}
		group := func(t int64) *historyGroup {
			g := groupOf[int32(t)]
			if by[g] == nil {
				by[g] = &historyGroup{GroupID: g}
			}
			return by[g]
		}
		for t, n := range killed {
			group(t).Killed += n
		}
		for t, n := range lost {
			group(t).Lost += n
		}
		groups := make([]historyGroup, 0, len(by))
		for _, g := range by {
			groups = append(groups, *g)
		}
		sort.Slice(groups, func(i, j int) bool {
			a, b := groups[i], groups[j]
			if a.Killed != b.Killed {
				return a.Killed > b.Killed
			}
			if a.Lost != b.Lost {
				return a.Lost > b.Lost
			}
			return a.GroupID < b.GroupID
		})
		months := make([]historyMonth, 0, len(rows))
		for i := len(rows) - 1; i >= 0; i-- {
			v := rows[i].Values
			m := historyMonth{
				Year: int(rows[i].Month / 100), Month: int(rows[i].Month % 100),
				Kills: v[stats.MonthKills], Points: v[stats.MonthPoints],
				ISKDestroyed: float64(v[stats.MonthISKDestroyed]) / 100,
				Losses:       v[stats.MonthLosses], PointsLost: v[stats.MonthPointsLost],
				ISKLost:  float64(v[stats.MonthISKLost]) / 100,
				Computed: v[stats.MonthComputed],
			}
			if d, l := v[stats.MonthISKDestroyed], v[stats.MonthISKLost]; d+l > 0 {
				m.Efficiency = math.Round(1000*float64(d)/float64(d+l)) / 10
			}
			months = append(months, m)
		}
		w.Header().Set("Cache-Control", "public, max-age=60")
		writeJSON(w, http.StatusOK, map[string]any{
			"complete": s.historyComplete() && groupOf != nil,
			"groups":   groups,
			"months":   months,
		})
	}
}

// historyComplete reports whether the monthly statistics cover the whole
// archive, with values.
func (s *Server) historyComplete() bool {
	if !s.store.MonthlyState().Done {
		return false
	}
	if vst, err := s.store.ValuesState(); err != nil || !vst.Done {
		return false
	}
	_, ok, err := s.store.HistorySynced()
	return err == nil && ok
}
